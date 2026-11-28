package desktop

import "testing"

func TestBatch1SameWebOriginAndNormalizeRoute(t *testing.T) {
	if !SameWebOrigin("http://127.0.0.1:7860/tray?mode=panel", "http://127.0.0.1:7860/") {
		t.Fatalf("expected exact loopback origin match")
	}
	for _, bad := range []string{
		"https://127.0.0.1:7860/",
		"http://127.0.0.1:8188/",
		"http://localhost:7860/",
		"https://evil.example/tray",
		"javascript:alert(1)",
		"file:///C:/Users/test.html",
	} {
		if SameWebOrigin(bad, "http://127.0.0.1:7860/") {
			t.Fatalf("expected origin mismatch for %q", bad)
		}
	}

	if got := NormalizeRoute("//evil.example/phish"); got != "/" {
		t.Fatalf("protocol-relative route must reset to '/', got %q", got)
	}
	if got := NormalizeRoute("https://evil.example/pool"); got != "/" {
		t.Fatalf("cross-host URL route must reset to '/', got %q", got)
	}
	if got := NormalizeRoute("http://127.0.0.1:7860/pool?tab=ssh"); got != "/pool?tab=ssh" {
		t.Fatalf("loopback URL route should strip origin cleanly, got %q", got)
	}
}
