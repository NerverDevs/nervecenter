package amazonquick

import (
	"strings"
	"testing"
)

func TestArtifactDetectionHelpers(t *testing.T) {
	cases := []struct {
		name       string
		text       string
		stub       bool
		cloud      bool
		needResolv bool
		failed     bool
	}{
		{"inline html", "<!DOCTYPE html><html><body>ok</body></html>", false, false, false, false},
		{"artifact tag", `<artifact type="html" src="workspace/artifacts/a.html"/>`, true, false, true, true},
		{"qw-file link", "Saved it: qw-file://workspace/artifacts/a.html", true, false, true, true},
		{"cloud refusal en", "The file is stored in the cloud, not local, so I cannot read it back.", false, true, true, true},
		{"cloud refusal zh", "文件在云端不在本地，取不出来。", false, true, true, true},
		{"empty", "   ", false, false, false, true},
		{"long content mentioning cloud", strings.Repeat("x", 800) + " a nice cloud shape in the sky", false, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := artifactStub(tc.text); got != tc.stub {
				t.Errorf("artifactStub = %v, want %v", got, tc.stub)
			}
			if got := cloudRefusal(tc.text); got != tc.cloud {
				t.Errorf("cloudRefusal = %v, want %v", got, tc.cloud)
			}
			if got := needsArtifactResolve(tc.text); got != tc.needResolv {
				t.Errorf("needsArtifactResolve = %v, want %v", got, tc.needResolv)
			}
			if got := extractionFailed(tc.text); got != tc.failed {
				t.Errorf("extractionFailed = %v, want %v", got, tc.failed)
			}
		})
	}
}
