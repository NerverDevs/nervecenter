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
		{"saved local refusal zh", "网关没有接受写文件调用，所以我把模型输出的HTML保存到了本机，文件可以直接用浏览器离线打开。", false, true, true, true},
		{"desktop app refusal zh", "目前没有可以连接到您电脑的设备，我无法直接在桌面上创建文件。请在您电脑上打开 AWS Quick 桌面应用。", false, true, true, true},
		{"empty", "   ", false, false, false, true},
		{"long content mentioning cloud", strings.Repeat("x", 800) + " a nice cloud shape in the sky", false, false, false, false},
		{"long html with local-save preamble", "保存为 .html 文件后可直接在浏览器离线打开：\n" + strings.Repeat("<div>x</div>", 80), false, false, false, false},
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
