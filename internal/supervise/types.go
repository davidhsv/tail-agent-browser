package supervise

import "time"

// Event records a single supervised HTTP request and its outcome.
type Event struct {
	Timestamp time.Time
	Method    string
	Path      string
	Detail    string
	Status    int
	Latency   time.Duration
	Err       string
}

// BannerInfo provides the startup summary displayed to the user.
type BannerInfo struct {
	Mode               string
	LocalAddr          string
	BaseURL            string
	CurlPrefix         string
	FallbackCurlPrefix string
	Token              string
	AllowDomains       []string
	ConfirmMode        string
	Persistent         bool
	StableToken        bool
	TailcatKey         string
}

// Logger renders the startup banner, live request events, and status messages.
type Logger interface {
	PrintBanner(info BannerInfo)
	LogAction(ev Event)
	LogInfo(msg string)
	LogWarn(msg string)
}
