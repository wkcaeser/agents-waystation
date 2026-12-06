package internal

import (
	"strings"
	"testing"
)

func TestContentDispositionPreservesDownloadName(t *testing.T) {
	ascii := contentDisposition("waystation-0.1.2-oauth-arm64.apk")
	if !strings.HasPrefix(ascii, "attachment;") || !strings.Contains(ascii, "waystation-0.1.2-oauth-arm64.apk") {
		t.Fatalf("ascii disposition = %q", ascii)
	}
	unicodeName := contentDisposition("项目报告.pdf")
	if !strings.HasPrefix(unicodeName, "attachment;") || !strings.Contains(unicodeName, "filename*=") {
		t.Fatalf("unicode disposition = %q", unicodeName)
	}
	if strings.Contains(unicodeName, "\n") || strings.Contains(unicodeName, "\r") {
		t.Fatalf("header injection in %q", unicodeName)
	}
}
