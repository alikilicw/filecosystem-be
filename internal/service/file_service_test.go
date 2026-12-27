package service

import "testing"

func TestWebPagesAreNotStoredAsWebPages(t *testing.T) {
	for _, declared := range []string{"text/html", "Text/HTML; charset=utf-8"} {
		mime, disposition := storedAs(canonicalMime(declared))
		if mime != "application/octet-stream" || disposition != "attachment" {
			t.Errorf("%q is stored as %q, %q", declared, mime, disposition)
		}
	}
	if mime, disposition := storedAs("image/png"); mime != "image/png" || disposition != "" {
		t.Errorf("image/png is stored as %q, %q", mime, disposition)
	}
}
