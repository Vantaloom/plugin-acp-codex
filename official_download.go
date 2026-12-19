package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// Codex's release packages (L42, B1: the download table lives in the adapter; the host only fetches and unpacks).
// The complete package `codex-package-<target>.tar.gz` is what OpenAI's own installer installs: `bin/codex[.exe]`,
// `bin/codex-code-mode-host`, `codex-resources/` (the Windows sandbox helpers) and `codex-path/rg`. The single-file
// `codex-<target>.exe.zip` used before lacked the helpers.
//   - github: the GitHub release, SHA-256 from the release API's asset digest;
//   - github-mirror: the same asset through a user-given prefix mirror, SHA-256 still from GitHub;
//   - npm (L54 ④): the platform npm package `@openai/codex@<version>-<platform>` (`package/vendor/<target>/bin/codex`)
//     from npmmirror / Tencent Cloud / Huawei Cloud / the official registry; the sha512 trusted through npm's registry
//     signature.

const codexRepo = "openai/codex"

var codexInstallSources = append([]adapterkit.InstallSource{
	{ID: adapterkit.SourceGitHub, SupportsVersionPin: true},
	{ID: adapterkit.SourceGitHubMirror, NeedsMirrorPrefix: true, SupportsVersionPin: true},
}, adapterkit.NpmInstallSources(nil, "")...)

// codexTarget is the platform's target triple and npm platform tag ("" = no official build).
func codexTarget(goos, goarch string) (triple, npmTag string) {
	switch goos + "/" + goarch {
	case "windows/amd64":
		return "x86_64-pc-windows-msvc", "win32-x64"
	case "windows/arm64":
		return "aarch64-pc-windows-msvc", "win32-arm64"
	case "darwin/arm64":
		return "aarch64-apple-darwin", "darwin-arm64"
	case "darwin/amd64":
		return "x86_64-apple-darwin", "darwin-x64"
	case "linux/amd64":
		return "x86_64-unknown-linux-musl", "linux-x64"
	case "linux/arm64":
		return "aarch64-unknown-linux-musl", "linux-arm64"
	default:
		return "", ""
	}
}

func codexBinaryName(goos string) string {
	if goos == "windows" {
		return "codex.exe"
	}
	return "codex"
}

func resolveCodexDownload(ctx context.Context, q adapterkit.ResolvedQuery, client *http.Client) (*acphostv1.AcpAdapterServiceResolveDownloadResponse, error) {
	triple, npmTag := codexTarget(q.Goos, q.Goarch)
	if triple == "" {
		return &acphostv1.AcpAdapterServiceResolveDownloadResponse{
			Notes: fmt.Sprintf("Codex 没有 %s/%s 的官方发布包，请手动指定可执行文件路径。", q.Goos, q.Goarch),
		}, nil
	}
	if reg, ok := adapterkit.NpmRegistryOf(q.Source); ok {
		return resolveCodexNpm(ctx, q, reg, triple, npmTag, client)
	}
	tag := ""
	if q.Version != "" {
		tag = "rust-v" + q.Version
	}
	rel, err := adapterkit.FetchGitHubRelease(ctx, client, codexRepo, tag)
	if err != nil {
		if errors.Is(err, adapterkit.ErrNotFound) && tag != "" {
			return nil, fmt.Errorf("Codex 没有 %s 这个版本", q.Version)
		}
		return nil, fmt.Errorf("查 Codex 的 GitHub 发布: %w", err)
	}
	version := adapterkit.ParseVersion(rel.TagName)
	asset := "codex-package-" + triple + ".tar.gz"
	url, sum, err := rel.Asset(asset)
	if err != nil {
		return nil, fmt.Errorf("Codex %s: %w", version, err)
	}
	notes := "OpenAI Codex 官方 GitHub 发布完整包 " + version
	if q.Source == adapterkit.SourceGitHubMirror {
		if url, err = adapterkit.ApplyMirrorPrefix(q.MirrorPrefix, url); err != nil {
			return nil, err
		}
		notes = "OpenAI Codex 完整包 " + version + "（GitHub 镜像，校验值取自 GitHub 官方）"
	}
	return &acphostv1.AcpAdapterServiceResolveDownloadResponse{
		DownloadUrl:       url,
		SuggestedFilename: "codex-" + version + "-" + triple + ".tar.gz",
		ExpectedSha256:    sum,
		Version:           version,
		ArchiveFormat:     "tar.gz",
		BinarySubpath:     "bin/" + codexBinaryName(q.Goos),
		Notes:             notes,
	}, nil
}

func resolveCodexNpm(ctx context.Context, q adapterkit.ResolvedQuery, reg adapterkit.NpmRegistry, triple, npmTag string, client *http.Client) (*acphostv1.AcpAdapterServiceResolveDownloadResponse, error) {
	version := q.Version
	if version == "" {
		v, err := adapterkit.FetchNpmDistTag(ctx, client, reg, "@openai/codex", "latest")
		if err != nil {
			return nil, err
		}
		version = v
	}
	dist, err := adapterkit.FetchNpmDist(ctx, client, reg, "@openai/codex", version+"-"+npmTag)
	if err != nil {
		return nil, err
	}
	return &acphostv1.AcpAdapterServiceResolveDownloadResponse{
		DownloadUrl:       dist.TarballURL,
		SuggestedFilename: "codex-" + version + "-" + npmTag + ".tgz",
		ExpectedSha256:    dist.SHA512,
		Version:           version,
		ArchiveFormat:     "tar.gz",
		BinarySubpath:     "package/vendor/" + triple + "/bin/" + codexBinaryName(q.Goos),
		Notes:             "OpenAI Codex npm 平台包 " + version + "（" + reg.Name + "，校验值有 npm 官方签名）",
	}, nil
}
