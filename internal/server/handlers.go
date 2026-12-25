package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/davidhsv/tail-agent-browser/internal/browser"
	"github.com/davidhsv/tail-agent-browser/internal/guide"
	"github.com/davidhsv/tail-agent-browser/internal/security"
	"github.com/davidhsv/tail-agent-browser/internal/tunnel"
)

type openRequest struct {
	URL string `json:"url"`
}

type fillRequest struct {
	Ref   string `json:"ref"`
	Value string `json:"value"`
}

type pressRequest struct {
	Key string `json:"key"`
}

type selectRequest struct {
	Ref   string `json:"ref"`
	Value string `json:"value"`
}

type stateJSONResponse struct {
	URL     string `json:"url"`
	IsDiff  bool   `json:"is_diff"`
	Warning string `json:"warning,omitempty"`
	Content string `json:"content"`
}

type healthResponse struct {
	OK         bool   `json:"ok"`
	Mode       string `json:"mode"`
	Persistent bool   `json:"persistent"`
	Detached   bool   `json:"detached"`
	Tunnel     string `json:"tunnel"`
}

type persistentDetachResponse struct {
	OK         bool   `json:"ok"`
	Detached   bool   `json:"detached"`
	Persistent bool   `json:"persistent"`
	Message    string `json:"message"`
}

func (s *Server) handleGuide(w http.ResponseWriter, r *http.Request) {
	rendered := guide.Render(s.getGuideParams())
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, rendered)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	detached := s.isDetached()
	tunnelStatus := tunnel.HealthOK
	if s.tunnelHealth != nil {
		tunnelStatus = s.tunnelHealth()
	}

	ok := !detached && (tunnelStatus == tunnel.HealthOK || tunnelStatus == tunnel.HealthLocal)
	status := http.StatusOK
	if !ok {
		status = http.StatusServiceUnavailable
	}

	writeJSON(w, status, healthResponse{
		OK:         ok,
		Mode:       s.mode,
		Persistent: s.persistent,
		Detached:   detached,
		Tunnel:     tunnelStatus,
	})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if s.isDetached() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	q := r.URL.Query()
	var opts browser.StateOptions

	if rawDiff := strings.TrimSpace(q.Get("diff")); rawDiff != "" {
		parsed, err := strconv.ParseBool(rawDiff)
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "invalid diff query parameter")
			return
		}
		opts.Diff = parsed
	}

	if rawDepth := strings.TrimSpace(q.Get("depth")); rawDepth != "" {
		depth, err := strconv.Atoi(rawDepth)
		if err != nil || depth <= 0 {
			writeError(w, r, http.StatusBadRequest, "depth must be a positive integer")
			return
		}
		opts.Depth = depth
	}

	opts.Selector = strings.TrimSpace(q.Get("selector"))

	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	switch format {
	case "", "text", "json":
	default:
		writeError(w, r, http.StatusBadRequest, "format must be text or json")
		return
	}

	s.cmdMu.Lock()
	if s.detached.Load() {
		s.cmdMu.Unlock()
		writeError(w, r, http.StatusGone, "session detached")
		return
	}
	res, err := s.browser.State(r.Context(), opts)
	if err == nil && res.URL != "" {
		s.currentURL = res.URL
	}
	s.cmdMu.Unlock()

	if err != nil {
		s.writeBrowserError(w, r, err)
		return
	}

	if opts.Diff {
		if res.URL != "" {
			setLogDetail(r, "diff "+res.URL)
		} else {
			setLogDetail(r, "diff")
		}
	} else if res.URL != "" {
		setLogDetail(r, res.URL)
	}

	var pageContent string
	if res.Snapshot != "" {
		pageContent = fmt.Sprintf("Title: %s\n%s", res.Title, res.Snapshot)
	} else {
		pageContent = fmt.Sprintf("Title: %s", res.Title)
	}

	wrapped, _, err := security.WrapUntrusted(pageContent)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "failed to wrap untrusted content")
		return
	}

	if format == "json" {
		writeJSON(w, http.StatusOK, stateJSONResponse{
			URL:     res.URL,
			IsDiff:  res.IsDiff,
			Warning: res.Warning,
			Content: wrapped,
		})
		return
	}

	mode := "full"
	if res.IsDiff {
		mode = "diff"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "URL: %s\n", res.URL)
	fmt.Fprintf(&b, "MODE: %s\n", mode)
	if res.Warning != "" {
		fmt.Fprintf(&b, "WARNING: %s\n", res.Warning)
	}
	b.WriteByte('\n')
	b.WriteString(wrapped)
	b.WriteByte('\n')

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, b.String())
}

func (s *Server) handleOpen(w http.ResponseWriter, r *http.Request) {
	if s.isDetached() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	var req openRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}
	setLogDetail(r, req.URL)

	if err := s.allowlist.CheckURL(req.URL); err != nil {
		switch {
		case errors.Is(err, security.ErrSchemeNotAllowed), errors.Is(err, security.ErrDomainNotAllowed):
			writeError(w, r, http.StatusForbidden, err.Error())
		case errors.Is(err, security.ErrInvalidURL):
			writeError(w, r, http.StatusBadRequest, err.Error())
		default:
			writeError(w, r, http.StatusBadRequest, err.Error())
		}
		return
	}

	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	if s.detached.Load() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	act := security.ActionContext{
		Endpoint:   "/open",
		Summary:    fmt.Sprintf("POST /open %s", req.URL),
		CurrentURL: s.currentURL,
		TargetURL:  req.URL,
		IsNewHost:  isNewHost(s.currentURL, req.URL),
	}
	if !s.confirmAction(w, r, act) {
		return
	}

	res, err := s.browser.Open(r.Context(), req.URL)
	if err != nil {
		s.writeBrowserError(w, r, err)
		return
	}

	if res.URL != "" {
		s.currentURL = res.URL
	} else {
		s.currentURL = req.URL
	}

	s.writeActionResult(w, r, res)
}

func (s *Server) handleClick(w http.ResponseWriter, r *http.Request) {
	if s.isDetached() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	var req browser.ClickRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	if strings.TrimSpace(req.Ref) == "" &&
		strings.TrimSpace(req.Role) == "" &&
		strings.TrimSpace(req.Text) == "" &&
		strings.TrimSpace(req.Label) == "" {
		writeError(w, r, http.StatusBadRequest, "click requires at least one locator: ref, role, text, or label")
		return
	}

	detail := formatClickDetail(req)
	setLogDetail(r, detail)

	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	if s.detached.Load() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	act := security.ActionContext{
		Endpoint:   "/click",
		Summary:    fmt.Sprintf("POST /click %s", detail),
		CurrentURL: s.currentURL,
		Ref:        req.Ref,
		Label:      clickLabel(req),
	}
	if !s.confirmAction(w, r, act) {
		return
	}

	res, err := s.browser.Click(r.Context(), req)
	if err != nil {
		s.writeBrowserError(w, r, err)
		return
	}

	if res.URL != "" {
		s.currentURL = res.URL
	}

	s.writeActionResult(w, r, res)
}

func (s *Server) handleFill(w http.ResponseWriter, r *http.Request) {
	if s.isDetached() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	var req fillRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	if strings.TrimSpace(req.Ref) == "" {
		writeError(w, r, http.StatusBadRequest, "fill requires a non-empty ref")
		return
	}
	setLogDetail(r, req.Ref)

	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	if s.detached.Load() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	act := security.ActionContext{
		Endpoint:   "/fill",
		Summary:    fmt.Sprintf("POST /fill %s", req.Ref),
		CurrentURL: s.currentURL,
		Ref:        req.Ref,
	}
	if !s.confirmAction(w, r, act) {
		return
	}

	res, err := s.browser.Fill(r.Context(), req.Ref, req.Value)
	if err != nil {
		s.writeBrowserError(w, r, err)
		return
	}

	if res.URL != "" {
		s.currentURL = res.URL
	}

	s.writeActionResult(w, r, res)
}

func (s *Server) handlePress(w http.ResponseWriter, r *http.Request) {
	if s.isDetached() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	var req pressRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	if strings.TrimSpace(req.Key) == "" {
		writeError(w, r, http.StatusBadRequest, "press requires a non-empty key")
		return
	}
	setLogDetail(r, req.Key)

	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	if s.detached.Load() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	act := security.ActionContext{
		Endpoint:   "/press",
		Summary:    fmt.Sprintf("POST /press %s", req.Key),
		CurrentURL: s.currentURL,
		Key:        req.Key,
	}
	if !s.confirmAction(w, r, act) {
		return
	}

	res, err := s.browser.Press(r.Context(), req.Key)
	if err != nil {
		s.writeBrowserError(w, r, err)
		return
	}

	if res.URL != "" {
		s.currentURL = res.URL
	}

	s.writeActionResult(w, r, res)
}

func (s *Server) handleSelect(w http.ResponseWriter, r *http.Request) {
	if s.isDetached() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	var req selectRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	if strings.TrimSpace(req.Ref) == "" {
		writeError(w, r, http.StatusBadRequest, "select requires a non-empty ref")
		return
	}
	if strings.TrimSpace(req.Value) == "" {
		writeError(w, r, http.StatusBadRequest, "select requires a non-empty value")
		return
	}
	detail := fmt.Sprintf("%s=%s", req.Ref, req.Value)
	setLogDetail(r, detail)

	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	if s.detached.Load() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	act := security.ActionContext{
		Endpoint:   "/select",
		Summary:    fmt.Sprintf("POST /select %s", detail),
		CurrentURL: s.currentURL,
		Ref:        req.Ref,
		Label:      req.Value,
	}
	if !s.confirmAction(w, r, act) {
		return
	}

	res, err := s.browser.Select(r.Context(), req.Ref, req.Value)
	if err != nil {
		s.writeBrowserError(w, r, err)
		return
	}

	if res.URL != "" {
		s.currentURL = res.URL
	}

	s.writeActionResult(w, r, res)
}

func (s *Server) handleWait(w http.ResponseWriter, r *http.Request) {
	if s.isDetached() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	var req browser.WaitRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	if err := validateWaitRequest(req); err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	setLogDetail(r, formatWaitDetail(req))

	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	if s.detached.Load() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	res, err := s.browser.Wait(r.Context(), req)
	if err != nil {
		s.writeBrowserError(w, r, err)
		return
	}

	if res.URL != "" {
		s.currentURL = res.URL
	}

	s.writeActionResult(w, r, res)
}

func (s *Server) handleDialog(w http.ResponseWriter, r *http.Request) {
	if s.isDetached() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	var req browser.DialogRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	switch req.Action {
	case "accept", "dismiss":
	default:
		writeError(w, r, http.StatusBadRequest, "dialog action must be accept or dismiss")
		return
	}
	setLogDetail(r, req.Action)

	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()

	if s.detached.Load() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	act := security.ActionContext{
		Endpoint:   "/dialog",
		Summary:    fmt.Sprintf("POST /dialog %s", req.Action),
		CurrentURL: s.currentURL,
		Label:      req.Action,
	}
	if !s.confirmAction(w, r, act) {
		return
	}

	res, err := s.browser.Dialog(r.Context(), req)
	if err != nil {
		s.writeBrowserError(w, r, err)
		return
	}

	if res.URL != "" {
		s.currentURL = res.URL
	}

	s.writeActionResult(w, r, res)
}

func (s *Server) handleScreenshot(w http.ResponseWriter, r *http.Request) {
	if s.isDetached() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	s.cmdMu.Lock()
	if s.detached.Load() {
		s.cmdMu.Unlock()
		writeError(w, r, http.StatusGone, "session detached")
		return
	}
	pngBytes, err := s.browser.Screenshot(r.Context())
	s.cmdMu.Unlock()

	if err != nil {
		s.writeBrowserError(w, r, err)
		return
	}

	w.Header().Set("Content-Type", "image/png")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pngBytes)
}

func (s *Server) handleDebugConsole(w http.ResponseWriter, r *http.Request) {
	if s.isDetached() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	s.cmdMu.Lock()
	if s.detached.Load() {
		s.cmdMu.Unlock()
		writeError(w, r, http.StatusGone, "session detached")
		return
	}
	out, err := s.browser.DebugConsole(r.Context())
	s.cmdMu.Unlock()

	if err != nil {
		s.writeBrowserError(w, r, err)
		return
	}

	wrapped, _, err := security.WrapUntrusted(out)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "failed to wrap untrusted content")
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, wrapped+"\n")
}

func (s *Server) handleDebugNetwork(w http.ResponseWriter, r *http.Request) {
	if s.isDetached() {
		writeError(w, r, http.StatusGone, "session detached")
		return
	}

	q := r.URL.Query()
	opts := browser.NetworkOptions{
		Filter: strings.TrimSpace(q.Get("filter")),
		Status: strings.TrimSpace(q.Get("status")),
		Method: strings.TrimSpace(q.Get("method")),
	}
	setLogDetail(r, formatNetworkDetail(opts))

	s.cmdMu.Lock()
	if s.detached.Load() {
		s.cmdMu.Unlock()
		writeError(w, r, http.StatusGone, "session detached")
		return
	}
	out, err := s.browser.DebugNetwork(r.Context(), opts)
	s.cmdMu.Unlock()

	if err != nil {
		s.writeBrowserError(w, r, err)
		return
	}

	wrapped, _, err := security.WrapUntrusted(out)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "failed to wrap untrusted content")
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, wrapped+"\n")
}

func (s *Server) handleDetach(w http.ResponseWriter, r *http.Request) {
	if s.persistent {
		writeJSON(w, http.StatusOK, persistentDetachResponse{
			OK:         true,
			Detached:   false,
			Persistent: true,
			Message:    "persistent mode enabled; session remains open",
		})
		return
	}

	s.cmdMu.Lock()
	if !s.detached.Load() {
		if err := s.browser.Detach(r.Context()); err != nil {
			s.cmdMu.Unlock()
			s.writeBrowserError(w, r, err)
			return
		}
		s.detached.Store(true)
	}
	s.cmdMu.Unlock()

	w.Header().Set("Connection", "close")
	writeJSON(w, http.StatusOK, map[string]bool{
		"ok":       true,
		"detached": true,
	})
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}

	s.triggerDetach()
}

func (s *Server) confirmAction(w http.ResponseWriter, r *http.Request, act security.ActionContext) bool {
	if s.confirmer == nil {
		return true
	}

	approved, err := s.confirmer.Confirm(r.Context(), act)
	if err != nil {
		if errors.Is(err, security.ErrNonInteractiveConfirm) {
			writeError(w, r, http.StatusForbidden, err.Error())
			return false
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			writeError(w, r, http.StatusRequestTimeout, "confirmation cancelled")
			return false
		}
		writeError(w, r, http.StatusForbidden, fmt.Sprintf("confirmation failed: %v", err))
		return false
	}

	if !approved {
		writeError(w, r, http.StatusForbidden, "action denied by user")
		return false
	}

	return true
}

func (s *Server) writeActionResult(w http.ResponseWriter, r *http.Request, res browser.ActionResult) {
	if res.Title != "" {
		wrapped, _, err := security.WrapUntrusted(res.Title)
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "failed to wrap untrusted title")
			return
		}
		res.Title = wrapped
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) writeBrowserError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, browser.ErrDetached):
		writeError(w, r, http.StatusGone, "session detached")
	case errors.Is(err, browser.ErrTabGone):
		writeError(w, r, http.StatusConflict, err.Error())
	case errors.Is(err, browser.ErrInvalidInput):
		writeError(w, r, http.StatusBadRequest, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, r, http.StatusGatewayTimeout, err.Error())
	default:
		writeError(w, r, http.StatusBadGateway, err.Error())
	}
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeError(w, r, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		if errors.Is(err, io.EOF) {
			writeError(w, r, http.StatusBadRequest, "request body must be valid JSON")
			return false
		}
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return false
	}

	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, r, http.StatusBadRequest, "invalid JSON body: unexpected trailing data")
		return false
	}

	return true
}

func isNewHost(currentURL, targetURL string) bool {
	tu, err := url.Parse(targetURL)
	if err != nil {
		return true
	}
	targetHost := strings.TrimSuffix(strings.ToLower(tu.Hostname()), ".")
	if targetHost == "" {
		return true
	}

	if strings.TrimSpace(currentURL) == "" {
		return true
	}
	cu, err := url.Parse(currentURL)
	if err != nil {
		return true
	}
	currentHost := strings.TrimSuffix(strings.ToLower(cu.Hostname()), ".")
	if currentHost == "" {
		return true
	}

	return currentHost != targetHost
}

func formatClickDetail(req browser.ClickRequest) string {
	var parts []string
	if req.Ref != "" {
		parts = append(parts, req.Ref)
	}
	if req.Role != "" {
		parts = append(parts, "role="+req.Role)
	}
	if req.Name != "" {
		parts = append(parts, "name="+req.Name)
	}
	if req.Text != "" {
		parts = append(parts, "text="+req.Text)
	}
	if req.Label != "" {
		parts = append(parts, "label="+req.Label)
	}
	return strings.Join(parts, " ")
}

func clickLabel(req browser.ClickRequest) string {
	var parts []string
	for _, s := range []string{req.Name, req.Text, req.Label, req.Role} {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, " ")
}

func validateWaitRequest(req browser.WaitRequest) error {
	if req.TimeoutMS < 0 {
		return errors.New("wait timeout_ms must be non-negative")
	}

	count := 0
	if req.Ref != "" {
		count++
	}
	if req.Text != "" {
		count++
	}
	if req.URL != "" {
		count++
	}
	if req.Load != "" {
		count++
	}
	if count != 1 {
		return errors.New("wait requires exactly one of ref, text, url, or load")
	}

	if req.Ref != "" && strings.TrimSpace(req.Ref) == "" {
		return errors.New("wait ref cannot be blank")
	}
	if req.URL != "" && strings.TrimSpace(req.URL) == "" {
		return errors.New("wait url cannot be blank")
	}
	if req.Load != "" {
		switch req.Load {
		case "load", "domcontentloaded", "networkidle":
		default:
			return fmt.Errorf("invalid wait load state %q (must be load, domcontentloaded, or networkidle)", req.Load)
		}
	}

	return nil
}

func formatWaitDetail(req browser.WaitRequest) string {
	switch {
	case req.Ref != "":
		return "ref=" + req.Ref
	case req.Text != "":
		return "text=" + req.Text
	case req.URL != "":
		return "url=" + req.URL
	case req.Load != "":
		return "load=" + req.Load
	default:
		return ""
	}
}

func formatNetworkDetail(opts browser.NetworkOptions) string {
	var parts []string
	if opts.Method != "" {
		parts = append(parts, "method="+opts.Method)
	}
	if opts.Status != "" {
		parts = append(parts, "status="+opts.Status)
	}
	if opts.Filter != "" {
		parts = append(parts, "filter="+opts.Filter)
	}
	return strings.Join(parts, " ")
}
