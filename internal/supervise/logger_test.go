package supervise

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFormatAgentPrompt_TailcatEphemeral(t *testing.T) {
	prompt := FormatAgentPrompt(BannerInfo{
		Mode:               "attach",
		LocalAddr:          "127.0.0.1:43210",
		BaseURL:            "http://tcAbc123",
		CurlPrefix:         "tailcat socks curl -s",
		FallbackCurlPrefix: "go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s",
		Token:              "secret-token-42",
	})

	wantSubstrings := []string{
		"You have access to my live browser via tail-agent-browser.",
		`tailcat socks curl -s -H "Authorization: Bearer secret-token-42" http://tcAbc123/guide`,
		"If tailcat is not installed in your environment, use:",
		`go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s -H "Authorization: Bearer secret-token-42" http://tcAbc123/guide`,
		"GET /state",
		"@ref",
		"GET /state?diff=true",
		"<<<UNTRUSTED_PAGE_CONTENT ...>>>",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q\nfull prompt:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "Allowed domains:") {
		t.Errorf("prompt without allowlist should not contain Allowed domains:\n%s", prompt)
	}
	if strings.Contains(prompt, "do NOT call POST /detach") {
		t.Errorf("ephemeral prompt should not contain persistent detach restriction:\n%s", prompt)
	}
	if strings.Contains(prompt, "\x1b[") {
		t.Errorf("prompt must not contain ANSI escape codes:\n%q", prompt)
	}
}

func TestFormatAgentPrompt_TailcatPersistentWithAllowlist(t *testing.T) {
	prompt := FormatAgentPrompt(BannerInfo{
		Mode:               "attach",
		LocalAddr:          "127.0.0.1:43210",
		BaseURL:            "http://tcStableAddr999/",
		CurlPrefix:         "tailcat socks curl -s",
		FallbackCurlPrefix: "go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s",
		Token:              "my-stable-secret",
		AllowDomains:       []string{"example.com", "*.docs.example.com"},
		Persistent:         true,
	})

	wantSubstrings := []string{
		"You have access to my live browser via tail-agent-browser.",
		`tailcat socks curl -s -H "Authorization: Bearer my-stable-secret" http://tcStableAddr999/guide`,
		"If tailcat is not installed in your environment, use:",
		`go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s -H "Authorization: Bearer my-stable-secret" http://tcStableAddr999/guide`,
		"Allowed domains: example.com, *.docs.example.com",
		"This is a persistent session — do NOT call POST /detach or close the browser when finished.",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(prompt, want) {
			t.Errorf("persistent prompt missing %q\nfull prompt:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "//guide") {
		t.Errorf("prompt produced double slash in guide URL:\n%s", prompt)
	}
}

func TestFormatAgentPrompt_LocalOnly(t *testing.T) {
	prompt := FormatAgentPrompt(BannerInfo{
		Mode:         "isolated",
		LocalAddr:    "127.0.0.1:9222",
		BaseURL:      "http://127.0.0.1:9222/",
		CurlPrefix:   "curl -s",
		Token:        "local-tok",
		AllowDomains: []string{"example.com", "docs.golang.org"},
	})

	wantSubstrings := []string{
		"You have access to my live browser via tail-agent-browser.",
		`curl -s -H "Authorization: Bearer local-tok" http://127.0.0.1:9222/guide`,
		"GET /state",
		"@ref",
		"GET /state?diff=true",
		"<<<UNTRUSTED_PAGE_CONTENT ...>>>",
		"Allowed domains: example.com, docs.golang.org",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(prompt, want) {
			t.Errorf("local-only prompt missing %q\nfull prompt:\n%s", want, prompt)
		}
	}
	if strings.Contains(strings.ToLower(prompt), "tailcat") {
		t.Errorf("local-only prompt must not mention tailcat:\n%s", prompt)
	}
	if strings.Contains(prompt, "//guide") {
		t.Errorf("local-only prompt produced double slash in guide URL:\n%s", prompt)
	}
}

func TestTerminalLogger_PrintBanner_TailcatWithFallback(t *testing.T) {
	var buf bytes.Buffer
	logger := NewTerminalLoggerWithColor(&buf, false)

	info := BannerInfo{
		Mode:               "attach",
		LocalAddr:          "127.0.0.1:43210",
		BaseURL:            "http://tcAbc123",
		CurlPrefix:         "tailcat socks curl -s",
		FallbackCurlPrefix: "go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s",
		Token:              "secret-token-42",
		AllowDomains:       nil,
		ConfirmMode:        "ask",
	}
	logger.PrintBanner(info)

	out := buf.String()
	wantSubstrings := []string{
		"tail-agent-browser",
		"attach",
		"Session:",
		"ephemeral",
		"127.0.0.1:43210",
		"any (http/https only)",
		"ask",
		"--- Copy & paste this prompt into Claude (or any AI agent) ---",
		FormatAgentPrompt(info),
		"--------------------------------------------------------------",
		`tailcat socks curl -s -H "Authorization: Bearer secret-token-42" http://tcAbc123/guide`,
		"If tailcat is not installed in your environment, use:",
		`go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s -H "Authorization: Bearer secret-token-42" http://tcAbc123/guide`,
		"Press Ctrl+C at any time to detach and shut down.",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(out, want) {
			t.Errorf("banner missing %q\nfull output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b[") {
		t.Errorf("plain banner unexpectedly contains ANSI escape sequences:\n%q", out)
	}
	if strings.Contains(out, "TAIL_AGENT_BROWSER_TOKEN") {
		t.Errorf("ephemeral banner without StableToken should not mention TAIL_AGENT_BROWSER_TOKEN:\n%s", out)
	}
	if strings.Contains(out, "persistent key:") {
		t.Errorf("banner without TailcatKey should not include persistent key line:\n%s", out)
	}
}

func TestTerminalLogger_PrintBanner_PersistentWithStableTokenAndKey(t *testing.T) {
	var buf bytes.Buffer
	logger := NewTerminalLoggerWithColor(&buf, false)

	info := BannerInfo{
		Mode:               "attach",
		LocalAddr:          "127.0.0.1:43210",
		BaseURL:            "http://tcStableAddr999",
		CurlPrefix:         "tailcat socks curl -s",
		FallbackCurlPrefix: "go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s",
		Token:              "my-stable-secret",
		AllowDomains:       []string{"example.com"},
		ConfirmMode:        "off",
		Persistent:         true,
		StableToken:        true,
		TailcatKey:         "browser-key-1",
	}
	logger.PrintBanner(info)

	out := buf.String()
	wantSubstrings := []string{
		"tail-agent-browser",
		"attach",
		"persistent (stays open across agent runs; POST /detach is a no-op)",
		"127.0.0.1:43210",
		"tailcat (persistent key: browser-key-1)",
		"Bearer token from TAIL_AGENT_BROWSER_TOKEN",
		"example.com",
		"off",
		"--- Copy & paste this prompt into Claude (or any AI agent) ---",
		FormatAgentPrompt(info),
		"--------------------------------------------------------------",
		"Allowed domains: example.com",
		"This is a persistent session — do NOT call POST /detach or close the browser when finished.",
		`tailcat socks curl -s -H "Authorization: Bearer my-stable-secret" http://tcStableAddr999/guide`,
		`go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s -H "Authorization: Bearer my-stable-secret" http://tcStableAddr999/guide`,
		"Press Ctrl+C at any time to detach and shut down.",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(out, want) {
			t.Errorf("persistent banner missing %q\nfull output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ephemeral") {
		t.Errorf("persistent banner should not contain 'ephemeral':\n%s", out)
	}
}

func TestTerminalLogger_PrintBanner_LocalOnlyMode(t *testing.T) {
	var buf bytes.Buffer
	logger := NewTerminalLoggerWithColor(&buf, false)

	info := BannerInfo{
		Mode:         "isolated",
		LocalAddr:    "127.0.0.1:9222",
		BaseURL:      "http://127.0.0.1:9222/",
		CurlPrefix:   "curl -s",
		Token:        "local-tok",
		AllowDomains: []string{"example.com", "docs.golang.org"},
		ConfirmMode:  "none",
	}
	logger.PrintBanner(info)

	out := buf.String()
	wantSubstrings := []string{
		"tail-agent-browser",
		"isolated",
		"127.0.0.1:9222",
		"example.com, docs.golang.org",
		"none",
		"--- Copy & paste this prompt into Claude (or any AI agent) ---",
		FormatAgentPrompt(info),
		"--------------------------------------------------------------",
		`curl -s -H "Authorization: Bearer local-tok" http://127.0.0.1:9222/guide`,
		"Press Ctrl+C at any time to detach and shut down.",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(out, want) {
			t.Errorf("banner missing %q\nfull output:\n%s", want, out)
		}
	}
	if strings.Contains(strings.ToLower(out), "tailcat") {
		t.Errorf("local-only banner must not mention tailcat:\n%s", out)
	}
	if strings.Contains(out, "//guide") {
		t.Errorf("banner produced double slash in guide URL:\n%s", out)
	}
}

func TestTerminalLogger_LogAction_PlainAndColored(t *testing.T) {
	ts := time.Date(2026, 12, 25, 14, 23, 5, 0, time.UTC)

	tests := []struct {
		name           string
		ev             Event
		wantStatusANSI string
		wantPlainParts []string
	}{
		{
			name: "2xx success with detail",
			ev: Event{
				Timestamp: ts,
				Method:    "POST",
				Path:      "/click",
				Detail:    "@e12",
				Status:    200,
				Latency:   42400 * time.Microsecond,
			},
			wantStatusANSI: ansiGreen + "200" + ansiReset,
			wantPlainParts: []string{"14:23:05", "POST", "/click", "@e12", "200", "42ms"},
		},
		{
			name: "4xx client error with err summary",
			ev: Event{
				Timestamp: ts,
				Method:    "POST",
				Path:      "/navigate",
				Detail:    "https://blocked.example",
				Status:    403,
				Latency:   1600 * time.Microsecond,
				Err:       "domain not allowed\nextra line",
			},
			wantStatusANSI: ansiYellow + "403" + ansiReset,
			wantPlainParts: []string{"14:23:05", "POST", "/navigate", "https://blocked.example", "403", "2ms", "err=domain not allowed extra line"},
		},
		{
			name: "5xx server error",
			ev: Event{
				Timestamp: ts,
				Method:    "GET",
				Path:      "/snapshot",
				Status:    502,
				Latency:   125 * time.Millisecond,
				Err:       "browser crashed",
			},
			wantStatusANSI: ansiRed + "502" + ansiReset,
			wantPlainParts: []string{"14:23:05", "GET", "/snapshot", "502", "125ms", "err=browser crashed"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var plainBuf bytes.Buffer
			plain := NewTerminalLoggerWithColor(&plainBuf, false)
			plain.LogAction(tc.ev)
			plainOut := plainBuf.String()

			if strings.Contains(plainOut, "\x1b[") {
				t.Errorf("plain log contains ANSI escape codes: %q", plainOut)
			}
			if gotLines := strings.Count(plainOut, "\n"); gotLines != 1 {
				t.Errorf("plain log lines = %d, want 1; output=%q", gotLines, plainOut)
			}
			for _, part := range tc.wantPlainParts {
				if !strings.Contains(plainOut, part) {
					t.Errorf("plain log missing %q: %q", part, plainOut)
				}
			}

			var colorBuf bytes.Buffer
			colored := NewTerminalLoggerWithColor(&colorBuf, true)
			colored.LogAction(tc.ev)
			colorOut := colorBuf.String()

			if gotLines := strings.Count(colorOut, "\n"); gotLines != 1 {
				t.Errorf("colored log lines = %d, want 1; output=%q", gotLines, colorOut)
			}
			if !strings.Contains(colorOut, tc.wantStatusANSI) {
				t.Errorf("colored log missing status ANSI %q: %q", tc.wantStatusANSI, colorOut)
			}
		})
	}
}

func TestTerminalLogger_NO_COLOR_Env(t *testing.T) {
	t.Run("NO_COLOR set disables color", func(t *testing.T) {
		t.Setenv("NO_COLOR", "1")
		var buf bytes.Buffer
		logger := NewTerminalLogger(&buf, false)
		logger.LogInfo("tunnel ready")
		logger.LogWarn("slow response")

		out := buf.String()
		if strings.Contains(out, "\x1b[") {
			t.Errorf("expected NO_COLOR env to disable ANSI codes, got: %q", out)
		}
		if !strings.Contains(out, "INFO") || !strings.Contains(out, "tunnel ready") {
			t.Errorf("missing INFO output: %q", out)
		}
		if !strings.Contains(out, "WARN") || !strings.Contains(out, "slow response") {
			t.Errorf("missing WARN output: %q", out)
		}
	})

	t.Run("NO_COLOR empty enables color unless noColor is true", func(t *testing.T) {
		t.Setenv("NO_COLOR", "")

		var colorBuf bytes.Buffer
		colored := NewTerminalLogger(&colorBuf, false)
		colored.PrintBanner(BannerInfo{
			Mode:       "attach",
			LocalAddr:  "127.0.0.1:43210",
			BaseURL:    "http://tcColor123",
			CurlPrefix: "tailcat socks curl -s",
			Token:      "tok-color",
		})
		coloredOut := colorBuf.String()
		if !strings.Contains(coloredOut, "\x1b[") {
			t.Errorf("expected colored banner to contain ANSI codes")
		}
		wantCmd := `tailcat socks curl -s -H "Authorization: Bearer tok-color" http://tcColor123/guide`
		if !strings.Contains(coloredOut, wantCmd) {
			t.Errorf("colored banner broke paste command %q:\n%s", wantCmd, coloredOut)
		}

		var plainBuf bytes.Buffer
		plain := NewTerminalLogger(&plainBuf, true)
		plain.LogInfo("plain info")
		if strings.Contains(plainBuf.String(), "\x1b[") {
			t.Errorf("expected noColor=true to disable ANSI codes, got: %q", plainBuf.String())
		}
	})
}

func TestTerminalLogger_ConcurrencySafety(t *testing.T) {
	var buf bytes.Buffer
	logger := NewTerminalLoggerWithColor(&buf, false)

	const workers = 12
	const perWorker = 25

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				logger.LogAction(Event{
					Timestamp: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
					Method:    "GET",
					Path:      fmt.Sprintf("/worker-%d/step-%d", id, i),
					Status:    200,
					Latency:   5 * time.Millisecond,
				})
				if i%5 == 0 {
					logger.LogInfo(fmt.Sprintf("worker-%d info-%d", id, i))
				}
				if i%7 == 0 {
					logger.LogWarn(fmt.Sprintf("worker-%d warn-%d", id, i))
				}
			}
		}(w)
	}
	wg.Wait()

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	wantActionLines := workers * perWorker
	wantInfoLines := workers * 5
	wantWarnLines := workers * 4 // i = 0, 7, 14, 21
	wantTotal := wantActionLines + wantInfoLines + wantWarnLines
	if len(lines) != wantTotal {
		t.Fatalf("total lines = %d, want %d", len(lines), wantTotal)
	}
	for idx, line := range lines {
		if strings.TrimSpace(line) == "" {
			t.Errorf("line %d is empty", idx)
		}
	}
}
