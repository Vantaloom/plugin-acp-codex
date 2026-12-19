package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// Real npm metadata of @openai/codex@0.178.0-win32-x64 (integrity and npm's registry signature, copied 2026-12-16), so
// the built-in npm key verifies it offline.
const codexNpmDoc = `{"name":"@openai/codex","version":"0.178.0-win32-x64","dist":{"tarball":"/@openai/codex/-/codex-0.178.0-win32-x64.tgz",` +
	`"integrity":"sha512-/U9I4O4fMDw6NHxvFhgtWnE0LVnQHIOz/dE8ktVFCH/K6dE/3AeDTa2/02KJ9/Itle7zxIyTjYepypJJmLnzAg==",` +
	`"signatures":[{"keyid":"SHA256:DhQ8wR5APBvFHLF/+Tc+AYvPOdTpcIDqOhxsBHRwC7U","sig":"MEUCIQClkQwPEGjHNPCbk1e0LKhMCexxNffZBFx0WWzeNNTiZQIgJ1ynXK6qHmtS69tJnXvp1qp08xTz4yHwOH07kdBjOH8="}]}}`

// codexReleaseServer fakes GitHub's quota-free release redirect + expanded_assets page and, under /reg/<source id>, every npm registry.
func codexReleaseServer(t *testing.T) *httptest.Server {
	t.Helper()
	sum := strings.Repeat("c0", 32)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/reg/") {
			rest := strings.TrimPrefix(p, "/reg/")
			p = rest[strings.Index(rest, "/"):]
			switch p {
			case "/-/package/@openai/codex/dist-tags":
				_, _ = w.Write([]byte(`{"latest":"0.178.0","beta":"0.1.0"}`))
			case "/@openai/codex/0.178.0-win32-x64":
				_, _ = w.Write([]byte(codexNpmDoc))
			default:
				http.NotFound(w, r)
			}
			return
		}
		switch p {
		case "/openai/codex/releases/latest":
			http.Redirect(w, r, srv.URL+"/openai/codex/releases/tag/rust-v0.178.0", http.StatusFound)
		case "/openai/codex/releases/expanded_assets/rust-v0.178.0", "/openai/codex/releases/expanded_assets/rust-v0.174.0":
			tag := "rust-v0.178.0"
			if strings.HasSuffix(p, "rust-v0.174.0") {
				tag = "rust-v0.174.0"
			}
			var items []string
			for _, triple := range []string{"x86_64-pc-windows-msvc", "aarch64-pc-windows-msvc", "aarch64-apple-darwin", "x86_64-apple-darwin", "x86_64-unknown-linux-musl", "aarch64-unknown-linux-musl"} {
				name := "codex-package-" + triple + ".tar.gz"
				items = append(items, `<li><a href="https://github.com/openai/codex/releases/download/`+tag+`/`+name+`">`+name+`</a><span>sha256:`+sum+`</span></li>`)
			}
			_, _ = w.Write([]byte("<ul>" + strings.Join(items, "") + "</ul>"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	oldGH := adapterkit.GitHubWebBase
	adapterkit.GitHubWebBase = srv.URL
	oldRegs := append([]adapterkit.NpmRegistry(nil), adapterkit.NpmRegistries...)
	for i := range adapterkit.NpmRegistries {
		adapterkit.NpmRegistries[i].Base = srv.URL + "/reg/" + adapterkit.NpmRegistries[i].SourceID
	}
	t.Cleanup(func() {
		adapterkit.GitHubWebBase = oldGH
		copy(adapterkit.NpmRegistries, oldRegs)
	})
	return srv
}

func codexQuery(goos, goarch, source, version, mirror string) adapterkit.ResolvedQuery {
	return adapterkit.ResolvedQuery{DownloadQuery: adapterkit.DownloadQuery{Goos: goos, Goarch: goarch, Source: source, Version: version, MirrorPrefix: mirror}}
}

// L42: Codex installs OpenAI's complete package (bin/codex + helpers) with GitHub's SHA-256; a platform without one says so.
func TestCodexDownloadPicksTheCompletePackageWithItsDigest(t *testing.T) {
	srv := codexReleaseServer(t)
	res, err := resolveCodexDownload(context.Background(), codexQuery("linux", "arm64", adapterkit.SourceGitHub, "", ""), srv.Client())
	if err != nil || res.GetDownloadUrl() != "https://github.com/openai/codex/releases/download/rust-v0.178.0/codex-package-aarch64-unknown-linux-musl.tar.gz" ||
		res.GetArchiveFormat() != "tar.gz" || res.GetBinarySubpath() != "bin/codex" || res.GetExpectedSha256() != strings.Repeat("c0", 32) || res.GetVersion() != "0.178.0" {
		t.Fatalf("%+v %v", res, err)
	}
	if res, err := resolveCodexDownload(context.Background(), codexQuery("plan9", "386", adapterkit.SourceGitHub, "", ""), nil); err != nil || res.GetDownloadUrl() != "" || res.GetNotes() == "" {
		t.Fatalf("no asset: %+v %v", res, err)
	}
}

func TestCodexDownloadPinsAndMirrors(t *testing.T) {
	srv := codexReleaseServer(t)
	ctx := context.Background()
	pinned, err := resolveCodexDownload(ctx, codexQuery("windows", "amd64", adapterkit.SourceGitHubMirror, "0.174.0", "https://gh.example"), srv.Client())
	if err != nil || pinned.GetDownloadUrl() != "https://gh.example/https://github.com/openai/codex/releases/download/rust-v0.174.0/codex-package-x86_64-pc-windows-msvc.tar.gz" ||
		pinned.GetBinarySubpath() != "bin/codex.exe" || pinned.GetVersion() != "0.174.0" {
		t.Fatalf("mirror pin: %+v %v", pinned, err)
	}
	if _, err := resolveCodexDownload(ctx, codexQuery("windows", "amd64", adapterkit.SourceGitHub, "0.1.0", ""), srv.Client()); err == nil || !strings.Contains(err.Error(), "没有 0.1.0") {
		t.Fatalf("missing version: %v", err)
	}
}

// L54 ④: every npm registry (npmmirror, Tencent, Huawei, official) serves the platform package from itself, with the
// sha512 that npm signed; a version the registry lacks is named with the registry.
func TestCodexDownloadFromEveryNpmRegistry(t *testing.T) {
	srv := codexReleaseServer(t)
	ctx := context.Background()
	for _, src := range []string{adapterkit.SourceNpmMirror, adapterkit.SourceNpmTencent, adapterkit.SourceNpmHuawei, adapterkit.SourceNpmOfficial} {
		res, err := resolveCodexDownload(ctx, codexQuery("windows", "amd64", src, "", ""), srv.Client())
		want := srv.URL + "/reg/" + src + "/@openai/codex/-/codex-0.178.0-win32-x64.tgz"
		if err != nil || res.GetDownloadUrl() != want || res.GetVersion() != "0.178.0" ||
			res.GetBinarySubpath() != "package/vendor/x86_64-pc-windows-msvc/bin/codex.exe" || !strings.HasPrefix(res.GetExpectedSha256(), "sha512:") {
			t.Fatalf("%s: %+v %v", src, res, err)
		}
	}
	_, err := resolveCodexDownload(ctx, codexQuery("darwin", "arm64", adapterkit.SourceNpmHuawei, "", ""), srv.Client())
	if err == nil || !strings.Contains(err.Error(), "华为云") || !strings.Contains(err.Error(), "0.178.0-darwin-arm64") {
		t.Fatalf("a missing platform package must name the registry: %v", err)
	}
}
