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
		"Session: ephemeral",
		"Transport: tailcat",
		"Allowed domains: example.com, *.docs.example.com",
		"Confirmation gate: destructive",
		`CALL='tailcat socks curl -s -H "Authorization: Bearer deadbeef1234"'`,
		`BASE='http://tcExampleAddr123'`,
		"# Fallback if tailcat is unavailable: use 'go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s' instead of 'tailcat socks curl -s'",
		"## Recommended Loop",
		"GET /state",
		"GET /state?diff=true",
		"## Endpoints",
		"GET /guide",
		"- GET /health — Bridge, session, and tunnel health status",
		`  $CALL "$BASE/health"`,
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
	if strings.Contains(out, "7. Persistent session:") {
		t.Errorf("ephemeral guide must not include persistent session rule 7")
	}
	if strings.Contains(out, "No-op in persistent mode") {
		t.Errorf("ephemeral guide must not describe POST /detach as persistent no-op")
	}
}

func TestRenderPersistentMode(t *testing.T) {
	out := Render(Params{
		Mode:        "attach",
		BaseURL:     "http://tcStableHost123",
		CurlPrefix:  "tailcat socks curl -s",
		Token:       "stable-tok",
		ConfirmMode: "off",
		Persistent:  true,
	})

	mustContain := []string{
		"Mode: attach",
		"Session: persistent (stays open across agent runs — do NOT detach)",
		"- GET /health — Bridge, session, and tunnel health status",
		`  $CALL "$BASE/health"`,
		"- POST /detach — No-op in persistent mode; leave the session open when done so subsequent agent runs can reuse it",
		"7. Persistent session: do NOT close tabs you did not open or try to shut down the bridge — leave the session open for subsequent runs.",
	}
	for _, needle := range mustContain {
		if !strings.Contains(out, needle) {
			t.Errorf("persistent guide missing expected text %q\n--- output ---\n%s", needle, out)
		}
	}

	if strings.Contains(out, "Session: ephemeral") {
		t.Errorf("persistent guide must not say Session: ephemeral")
	}
	if strings.Contains(out, "End the session and shut down the bridge") {
		t.Errorf("persistent guide must not describe POST /detach as shutting down the bridge")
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
		"Transport: local HTTP",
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

	if strings.Contains(strings.ToLower(out), "tailcat") {
		t.Errorf("local guide must not reference tailcat when FallbackCurlPrefix is empty:\n%s", out)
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
	if !strings.Contains(out, "Transport: local HTTP") {
		t.Errorf("expected default transport 'local HTTP'")
	}
	if !strings.Contains(out, "Confirmation gate: off") {
		t.Errorf("expected default confirmation gate 'off'")
	}
	if !strings.Contains(out, `CALL='curl -s -H "Authorization: Bearer tok"'`) {
		t.Errorf("expected default curl prefix 'curl -s'")
	}
	if strings.Contains(strings.ToLower(out), "tailcat") {
		t.Errorf("default local guide must not reference tailcat:\n%s", out)
	}
}
