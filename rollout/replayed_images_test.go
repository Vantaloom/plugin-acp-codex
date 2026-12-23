package rollout

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
)

// A replayed message brings its images along, an image-only one included; an image that is gone is said to be.
func TestReplayKeepsTheUsersImages(t *testing.T) {
	shot := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(shot, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	images := func(paths ...string) string {
		var refs []map[string]string
		for _, p := range paths {
			refs = append(refs, map[string]string{"mediaType": "image/png", "path": p})
		}
		raw, _ := json.Marshal(map[string]any{"images": refs})
		return string(raw)
	}
	raw, _ := json.Marshal(CanonicalRoundsToResponseItems([]*acphostv1.CanonicalRound{{Items: []*acphostv1.CanonicalTurnItem{
		{Kind: "user", Text: "what is this", ArgumentsJson: images(shot, filepath.Join(filepath.Dir(shot), "gone.png"))},
		{Kind: "user", ArgumentsJson: images(shot)},
	}}}))
	got := string(raw)
	if strings.Count(got, `"image_url":"data:image/png;base64,cG5n"`) != 2 || !strings.Contains(got, "what is this") || !strings.Contains(got, "gone.png: this image is no longer available") {
		t.Fatalf("replayed: %s", got)
	}
}
