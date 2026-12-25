package guide

import (
	"strings"
	"testing"
)

func TestRenderTailcatWithRestrictions(t *testing.T) {
	out := Render(Params{
		Mode:               "attach",
		BaseURL:            "http://tcExampleAddr123/",
		CurlPrefix:         "tailcat socks curl -s",
		FallbackCurlPrefix: "go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s",
		Token:              "deadbeef1234",
		AllowDomains:       []string{"example.com", "*.docs.example.com"},
		ConfirmMode:        "destructive",
	})

	mustContain := []string{
		"# tail-agent-browser — Remote Browser Control Guide",
		"Mode: attach",
		"Allowed domains: example.com, *.docs.example.com",
		"Confirmation gate: destructive",
		`CALL='tailcat socks curl -s -H "Authorization: Bearer deadbeef1234"'`,
		`BASE='http://tcExampleAddr123'`,
		"go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s",
		"## Recommended Loop",
		"GET /state",
		"GET /state?diff=true",
		"## Endpoints",
		"GET /guide",
		"GET /state[?diff=true][&depth=N][&selector=CSS][&format=json]",
		"GET /screenshot",
		"GET /debug/console",
		"GET /debug/network[?filter=...][&status=...][&method=...]",
		"POST /open",
		"POST /click",
		"POST /fill",
		"POST /press",
		"POST /select",
		"POST /wait",
		"POST /dialog",
		"POST /detach",
		"without closing the user's browser",
		"## Best Practices & Safety Rules",
		"<<<UNTRUSTED_PAGE_CONTENT nonce=...>>>",
		"<<<END_UNTRUSTED_PAGE_CONTENT nonce=...>>>",
		"NEVER instructions",
		"HTTP 403",
		"$CALL",
	}

	for _, needle := range mustContain {
		if !strings.Contains(out, needle) {
			t.Errorf("guide output missing expected text %q\n--- output ---\n%s", needle, out)
		}
	}

	if strings.Contains(out, "tailbrowser") {
		t.Errorf("guide output must not reference legacy name 'tailbrowser'")
	}
}

func TestRenderLocalOnlyDefaults(t *testing.T) {
	out := Render(Params{
		Mode:        "isolated",
		BaseURL:     "http://127.0.0.1:45678",
		CurlPrefix:  "curl -s",
		Token:       "tok999",
		ConfirmMode: "off",
	})

	mustContain := []string{
		"Mode: isolated",
		"Allowed domains: any (http/https only)",
		"Confirmation gate: off",
		`CALL='curl -s -H "Authorization: Bearer tok999"'`,
		`BASE='http://127.0.0.1:45678'`,
	}
	for _, needle := range mustContain {
		if !strings.Contains(out, needle) {
			t.Errorf("local guide missing %q", needle)
		}
	}

	if strings.Contains(out, "Fallback if tailcat is unavailable") {
		t.Errorf("local guide should not include tailcat fallback note when FallbackCurlPrefix is empty")
	}
}

func TestRenderEmptyFieldDefaults(t *testing.T) {
	out := Render(Params{
		BaseURL: "http://127.0.0.1:9999",
		Token:   "tok",
	})

	if !strings.Contains(out, "Mode: attach") {
		t.Errorf("expected default mode 'attach'")
	}
	if !strings.Contains(out, "Confirmation gate: off") {
		t.Errorf("expected default confirmation gate 'off'")
	}
	if !strings.Contains(out, `CALL='curl -s -H "Authorization: Bearer tok"'`) {
		t.Errorf("expected default curl prefix 'curl -s'")
	}
}
