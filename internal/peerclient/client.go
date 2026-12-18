// Package peerclient is the agent side of the peer hub (internal/peer): a
// small HTTP client for the hub's agent operations, an SSE reader and the
// listener loop. It backs cmd/peer, a static binary that runs on every host,
// so it must not import internal/peer, tailscale.com or anything with cgo.
//
// The structs mirror the hub's wire types (internal/peer/wire.go).
package peerclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ogglord/homelab-peer/internal/peerdata"
)

// DataCaps is what a listener reports it can do on the data plane.
type DataCaps struct {
	Receive  bool     `json:"receive"`
	Port     int      `json:"port,omitempty"`
	Features []string `json:"features,omitempty"`
}

type Hello struct {
	Instance  string    `json:"instance"`
	StartedAt time.Time `json:"started_at"`
	// Runs is the lease report: the request ids this listener still runs,
	// including a claim in flight and a result or park not yet reported.
	Runs []string `json:"runs,omitempty"`
	// GateUnverified says the run gate's canary has not passed on this
	// host, so the listener claims nothing.
	GateUnverified bool `json:"gate_unverified,omitempty"`
	// SupportsRequireApproval says this listener enforces per-request
	// require_approval in its hook.
	SupportsRequireApproval bool `json:"supports_require_approval,omitempty"`
	// Version is the peer binary's build commit; the hub shows it per host.
	Version string `json:"version,omitempty"`
	// Description is a short line on what this host is for.
	Description string `json:"description,omitempty"`
	// DataAddr is the optional tailnet IPv4 reported by the HA add-on's tailscaled.
	DataAddr string `json:"data_addr,omitempty"`
	// Data is what this listener can do on the data plane.
	Data DataCaps `json:"data"`
}

// Identity is PeerIdentity: the caller as the hub sees it.
type Identity struct {
	Node  string   `json:"node"`
	Host  string   `json:"host"`
	Role  string   `json:"role"`
	Kinds []string `json:"kinds"`
	// Cancel (hello only) lists the reported runs the hub no longer holds
	// as running for this instance; the listener stops them.
	Cancel []string `json:"cancel"`
	// DataAddr is this host's tailnet data address as the hub sees it.
	DataAddr string `json:"data_addr,omitempty"`
}

type Send struct {
	ID              string `json:"id"`
	Kind            string `json:"kind"`
	Sender          string `json:"sender,omitempty"`
	Target          string `json:"target"`
	Phase           string `json:"phase,omitempty"`
	Body            string `json:"body,omitempty"`
	Text            string `json:"text,omitempty"`             // request only
	Repo            string `json:"repo,omitempty"`             // request only
	RequireApproval bool   `json:"require_approval,omitempty"` // request only
	RequestID       string `json:"request_id,omitempty"`
	// Files go with a request; their bytes are pushed by this host's
	// listener from the spool (SpoolFiles).
	Files []peerdata.File `json:"files,omitempty"`
}

type SendResult struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Outcome  string `json:"outcome"`
	Seq      *int64 `json:"seq,omitempty"`
	Replayed bool   `json:"replayed"`
}

// Message kinds a client sends.
const (
	KindRequest = "request"
	KindStatus  = "status"
)

// OutcomeStored is the outcome of an accepted request or status.
const OutcomeStored = "stored"

// Problem codes the client acts on.
const (
	CodeSuperseded   = "superseded"
	CodeNoCapability = "no_capability"
	CodeBusy         = "busy"
	CodeNotClaimable = "not_claimable"
	CodeNotRunning   = "not_running"
)

// Accepted reports whether the hub took the message.
func (r SendResult) Accepted() bool { return r.Outcome == OutcomeStored }

type Message struct {
	Seq       int64     `json:"seq"`
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Sender    string    `json:"sender"`
	Target    string    `json:"target"`
	Phase     *string   `json:"phase"`
	Body      *string   `json:"body"`
	RequestID *string   `json:"request_id"`
	CreatedAt time.Time `json:"created_at"`
	Delivered bool      `json:"delivered"`
	Read      bool      `json:"read"`
}

// Phases is the fixed set a status carries (PeerPhase).
var Phases = []string{"info", "started", "progress", "blocked", "done", "failed"}

// Problem is a problem+json answer from the hub.
type Problem struct {
	Status int    `json:"status"`
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
}

func (p *Problem) Error() string {
	if p.Detail != "" {
		return fmt.Sprintf("hub answered %d %s: %s", p.Status, p.Code, p.Detail)
	}
	return fmt.Sprintf("hub answered %d %s", p.Status, p.Code)
}

// IsProblem reports whether err is a hub problem with this code.
func IsProblem(err error, code string) bool {
	var p *Problem
	return errors.As(err, &p) && p.Code == code
}

// UnreachableError is a request that never got an HTTP answer from the hub.
type UnreachableError struct {
	Hub string
	Err error
}

func (e *UnreachableError) Error() string { return fmt.Sprintf("hub %s unreachable: %v", e.Hub, e.Err) }
func (e *UnreachableError) Unwrap() error { return e.Err }

// EnvHubURL names the hub origin in the environment: the --hub default, and
// what the launcher hands a run so its peer commands reach the same hub.
const EnvHubURL = "PEER_HUB_URL"

// requestTimeout bounds every request but the stream.
const requestTimeout = 30 * time.Second

// Client talks to one hub's agent operations.
type Client struct {
	base string // origin, no trailing slash, no /api
	http *http.Client
	// RunToken, when set, goes along with every Send as X-Peer-Run-Token,
	// binding the message to the run's request. The caller fills it in (the
	// peer CLI from PEER_RUN_TOKEN); the client never reads the environment.
	RunToken string
}

// New returns a client for the hub at hubURL, its tailnet origin such as
// http://100.64.0.1:7790 (a trailing /api is accepted; a missing scheme means
// http).
func New(hubURL string) (*Client, error) {
	u := strings.TrimSpace(hubURL)
	if u == "" {
		return nil, errors.New("no hub address: pass --hub or set " + EnvHubURL)
	}
	if !strings.Contains(u, "://") {
		u = "http://" + u
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("hub address %q is not an http URL", hubURL)
	}
	u = strings.TrimSuffix(strings.TrimRight(u, "/"), "/api")
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &Client{base: u, http: &http.Client{Transport: &http.Transport{
		DialContext:           dialer.DialContext,
		ResponseHeaderTimeout: requestTimeout,
		MaxIdleConns:          4,
		IdleConnTimeout:       90 * time.Second,
	}}}, nil
}

// Base is the hub origin the client dials.
func (c *Client) Base() string { return c.base }

// HostPort is the hub's host:port, for a plain TCP reach check.
func (c *Client) HostPort() string {
	u, _ := url.Parse(c.base)
	if u.Port() != "" {
		return u.Host
	}
	if u.Scheme == "https" {
		return net.JoinHostPort(u.Hostname(), "443")
	}
	return net.JoinHostPort(u.Hostname(), "80")
}

// Hello registers this listener instance and answers the caller's identity.
func (c *Client) Hello(ctx context.Context, h Hello) (Identity, error) {
	h.StartedAt = h.StartedAt.UTC()
	var id Identity
	return id, c.do(ctx, http.MethodPost, "/peer/hello", h, &id)
}

// Identity answers the caller's identity without registering a listener.
func (c *Client) Identity(ctx context.Context) (Identity, error) {
	var id Identity
	return id, c.do(ctx, http.MethodGet, "/peer/identity", nil, &id)
}

// Send sends one request or status. With RunToken set the run token goes
// along as X-Peer-Run-Token, which binds the message to the run's request;
// the hub refuses a request sent with one.
func (c *Client) Send(ctx context.Context, s Send) (SendResult, error) {
	var r SendResult
	var hdr http.Header
	if c.RunToken != "" {
		hdr = http.Header{"X-Peer-Run-Token": {c.RunToken}}
	}
	return r, c.doWith(ctx, http.MethodPost, "/peer/send", hdr, s, &r)
}

// Cancel cancels a non-ended thread sent by this host.
func (c *Client) Cancel(ctx context.Context, id string) (Request, error) {
	var r Request
	return r, c.do(ctx, http.MethodPost, "/peer/requests/"+url.PathEscape(id)+"/cancel", nil, &r)
}

// Close closes an open thread sent by this host.
func (c *Client) Close(ctx context.Context, id string) (Request, error) {
	var r Request
	return r, c.do(ctx, http.MethodPost, "/peer/threads/"+url.PathEscape(id)+"/close", nil, &r)
}

// ReplyResult is the hub's answer to posting a starter message in a thread.
type ReplyResult struct {
	Request Request       `json:"request"`
	Message ThreadMessage `json:"message"`
}

// Reply appends a starter message to open thread id.
func (c *Client) Reply(ctx context.Context, id, text string) (ReplyResult, error) {
	var out ReplyResult
	var hdr http.Header
	if c.RunToken != "" {
		hdr = http.Header{"X-Peer-Run-Token": {c.RunToken}}
	}
	return out, c.doWith(ctx, http.MethodPost, "/peer/threads/"+url.PathEscape(id)+"/messages", hdr, map[string]string{"text": text}, &out)
}

// MarkThreadRead marks delivered starter messages of running thread ref as read.
func (c *Client) MarkThreadRead(ctx context.Context, ref RunRef) error {
	return c.do(ctx, http.MethodPost, "/peer/threads/"+url.PathEscape(ref.RequestID)+"/read", map[string]any{
		"attempt":   ref.Attempt,
		"instance":  ref.Instance,
		"run_token": ref.Token,
	}, nil)
}

// ThreadMessage is one message in a thread's conversation.
type ThreadMessage struct {
	Seq         int64      `json:"seq"`
	Side        string     `json:"side"` // "starter" or "target"
	Text        string     `json:"text"`
	TurnOutcome *string    `json:"turn_outcome,omitempty"`
	TurnReason  *string    `json:"turn_reason,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	DeliveredAt *time.Time `json:"delivered_at,omitempty"`
	ReadAt      *time.Time `json:"read_at,omitempty"`
	Files       []FileInfo `json:"files,omitempty"`
}

// FileInfo is one file of a starter message as the hub records it.
type FileInfo struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	State  string `json:"state"` // pending, received or failed
}

// FileFrame is a file event on the listener's stream (`event: file`): the
// hub announcing a file this host receives, releasing one it pushes, or
// (Drop) telling it to forget one.
type FileFrame struct {
	ThreadID  string    `json:"thread_id"`
	Seq       int64     `json:"seq"`
	Name      string    `json:"name"`
	Size      int64     `json:"size"`
	SHA256    string    `json:"sha256"`
	From      string    `json:"from"`
	FromAddr  string    `json:"from_addr,omitempty"`
	To        string    `json:"to"`
	ToAddr    string    `json:"to_addr,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	Drop      bool      `json:"drop,omitempty"`
	Result    bool      `json:"result,omitempty"` // a target's result file, for the starter
}

// FilePending is a file not yet received (FileInfo.State); a file then
// becomes received, or failed.
const FilePending = "pending"

// File report states (ReportFile).
const (
	FileReceived     = "received"
	FileHashMismatch = "hash_mismatch"
	FileMissing      = "missing"
	FileRefused      = "refused"
)

// ReportFile tells the hub what became of one file: this host received it
// or got other bytes (its receiver), or its copy is gone or the receiver
// refused this host (its pusher).
func (c *Client) ReportFile(ctx context.Context, threadID string, seq int64, sha256, state string) error {
	return c.do(ctx, http.MethodPost, "/peer/files/report", map[string]any{
		"thread_id": threadID, "seq": seq, "sha256": sha256, "state": state,
	}, nil)
}

type Request struct {
	ID               string          `json:"id"`
	Sender           string          `json:"sender"`
	Target           string          `json:"target"`
	Text             string          `json:"text"`
	Repo             *string         `json:"repo,omitempty"`
	State            string          `json:"state"`
	Attempt          int64           `json:"attempt"`
	Turn             int64           `json:"turn"`
	Instance         *string         `json:"instance"`
	ApprovalCycles   int64           `json:"approval_cycles"`
	Tool             *string         `json:"tool"`
	Step             *string         `json:"step"`
	StepHash         *string         `json:"step_hash"`
	Reason           *string         `json:"reason"`
	Summary          *string         `json:"summary"`
	LastTurnOutcome  *string         `json:"last_turn_outcome,omitempty"`
	ClosedReason     *string         `json:"closed_reason,omitempty"`
	ParentID         *string         `json:"parent_id"`
	ParkKind         *string         `json:"park_kind"`
	ParkReason       *string         `json:"park_reason"`
	Fingerprint      *string         `json:"fingerprint"`
	PromptID         *string         `json:"prompt_id"`
	SpentUSD         float64         `json:"spent_usd"`
	UsedSeconds      int64           `json:"used_seconds"`
	AllowanceUSD     float64         `json:"allowance_usd"`
	AllowanceSeconds int64           `json:"allowance_seconds"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
	DeliveredAt      *time.Time      `json:"delivered_at"`
	ClaimedAt        *time.Time      `json:"claimed_at"`
	ExpiresAt        *time.Time      `json:"expires_at"`
	ClosesAt         *time.Time      `json:"closes_at,omitempty"`
	NotifiedAt       *time.Time      `json:"notified_at"`
	Granted          bool            `json:"granted"`                    // whole thread approved
	GrantedScope     *string         `json:"granted_scope,omitempty"`    // "thread"
	RequireApproval  bool            `json:"require_approval,omitempty"` // parks every non-allow-listed call
	MessageCount     int             `json:"message_count,omitempty"`
	Messages         []ThreadMessage `json:"messages,omitempty"`
}

// Thread states and turn outcomes the client acts on.
const (
	StateApproved  = "approved"
	StateParked    = "parked"
	StateIdle      = "idle"
	StateClosed    = "closed"
	StateDone      = "done"
	StateFailed    = "failed"
	StateDenied    = "denied"
	StateExpired   = "expired"
	StateCancelled = "cancelled"
)

// Terminal reports whether the thread has ended: closed, expired or cancelled.
func (r Request) Terminal() bool {
	switch r.State {
	case StateClosed, StateExpired, StateCancelled:
		return true
	}
	return false
}

// TurnEnded reports whether the current turn is no longer active (idle or ended).
func (r Request) TurnEnded() bool {
	return r.State == StateIdle || r.Terminal()
}

// RequestFrame is a pushed turn (`event: request`). It has no sequence and may
// arrive more than once; claiming it with its Attempt is what starts at most
// one run. Step authorization is returned explicitly by Claim, never here.
type RequestFrame struct {
	ID             string    `json:"id"`
	Sender         string    `json:"sender"`
	Target         string    `json:"target"`
	Text           string    `json:"text"`
	Repo           *string   `json:"repo,omitempty"`
	State          string    `json:"state"`
	Attempt        int64     `json:"attempt"`
	Turn           int64     `json:"turn"`
	ApprovalCycles int64     `json:"approval_cycles"`
	ParentID       *string   `json:"parent_id"`
	CreatedAt      time.Time `json:"created_at"`
	ExpiresAt      time.Time `json:"expires_at"`
}

// ClaimThread holds the thread messages handed to the listener on claim.
type ClaimThread struct {
	NewMessages []ThreadMessage `json:"new_messages,omitempty"`
	History     []ThreadMessage `json:"history,omitempty"`
}

type ClaimResult struct {
	Request  Request `json:"request"`
	RunToken string  `json:"run_token"`
	// RemainingUSD and RemainingSeconds are the thread's allowance left:
	// the run's budget and deadline.
	RemainingUSD     float64     `json:"remaining_usd"`
	RemainingSeconds int64       `json:"remaining_seconds"`
	ApprovedStepHash string      `json:"approved_step_hash,omitempty"`
	ApprovedStepText string      `json:"approved_step_text,omitempty"`
	LimitApproved    bool        `json:"limit_approved,omitempty"`
	DeniedReason     string      `json:"denied_reason,omitempty"`
	DeniedStep       string      `json:"denied_step,omitempty"`
	Thread           ClaimThread `json:"thread"`
}

// Claim starts a run of a pushed turn at the frame's attempt for this
// listener instance and returns its run token, explicit step/limit
// authorization, and thread messages (history only when !hasSession).
func (c *Client) Claim(ctx context.Context, requestID string, attempt int64, instance string, hasSession bool) (ClaimResult, error) {
	var r ClaimResult
	return r, c.do(ctx, http.MethodPost, "/peer/claim", map[string]any{
		"request_id": requestID, "attempt": attempt, "instance": instance, "has_session": hasSession,
	}, &r)
}

type ParkPost struct {
	RequestID   string  `json:"request_id"`
	Attempt     int64   `json:"attempt"`
	Instance    string  `json:"instance"`
	RunToken    string  `json:"run_token"`
	Kind        string  `json:"kind,omitempty"` // step (default) or limit
	Tool        string  `json:"tool,omitempty"`
	Step        string  `json:"step,omitempty"`
	StepHash    string  `json:"step_hash,omitempty"` // 64 hex digits; empty for a limit park
	Reason      string  `json:"reason,omitempty"`
	SpentUSD    float64 `json:"spent_usd"`
	UsedSeconds int64   `json:"used_seconds"`
	Grantable   bool    `json:"grantable,omitempty"` // the untrusted-sender rule parked it
}

// Park records a run's blocked step, or its reaching the allowance, and
// parks its request.
func (c *Client) Park(ctx context.Context, p ParkPost) (Request, error) {
	var r Request
	return r, c.do(ctx, http.MethodPost, "/peer/park", p, &r)
}

type ResultPost struct {
	RequestID   string  `json:"request_id"`
	Attempt     int64   `json:"attempt"`
	Instance    string  `json:"instance"`
	Outcome     string  `json:"outcome"`          // done or failed
	Reason      string  `json:"reason,omitempty"` // failed only
	Summary     string  `json:"summary,omitempty"`
	SpentUSD    float64 `json:"spent_usd"`
	UsedSeconds int64   `json:"used_seconds"`
	// Files are the run's result files, copied into the spool.
	Files []peerdata.File `json:"files,omitempty"`
}

type ResultAck struct {
	Request   Request `json:"request"`
	Discarded bool    `json:"discarded"`
}

// PostResult finishes a running request with the listener's derived outcome.
func (c *Client) PostResult(ctx context.Context, p ResultPost) (ResultAck, error) {
	var r ResultAck
	return r, c.do(ctx, http.MethodPost, "/peer/result", p, &r)
}

// Request reads request id.
func (c *Client) Request(ctx context.Context, id string) (Request, error) {
	var r Request
	return r, c.do(ctx, http.MethodGet, "/peer/requests/"+url.PathEscape(id), nil, &r)
}

// RequestDetail is a request and its linked status/result messages.
type RequestDetail struct {
	Request  Request   `json:"request"`
	Messages []Message `json:"messages"`
}

// RequestDetail reads a request and its linked messages.
func (c *Client) RequestDetail(ctx context.Context, id string) (RequestDetail, error) {
	var d RequestDetail
	if err := c.do(ctx, http.MethodGet, "/peer/requests/"+url.PathEscape(id)+"/detail", nil, &d); err != nil {
		return RequestDetail{}, err
	}
	if d.Messages == nil {
		d.Messages = []Message{}
	}
	return d, nil
}

// HostInfo is a peer host as GET /peer/hosts reports it.
type HostInfo struct {
	Name         string    `json:"name"`
	Up           bool      `json:"up"`
	Busy         bool      `json:"busy"`
	LastSeenAt   time.Time `json:"last_seen_at"`
	Version      string    `json:"version,omitempty"`
	VersionState string    `json:"version_state,omitempty"`
	Gate         string    `json:"gate"`
	Description  string    `json:"description,omitempty"`
	DataAddr     string    `json:"data_addr,omitempty"`
	Data         DataCaps  `json:"data"`
	Role         string    `json:"role,omitempty"`
	User         string    `json:"user,omitempty"`
}

// Hosts returns every host known to the hub and its live listener state.
func (c *Client) Hosts(ctx context.Context) ([]HostInfo, error) {
	var hs []HostInfo
	if err := c.do(ctx, http.MethodGet, "/peer/hosts", nil, &hs); err != nil {
		return nil, err
	}
	if hs == nil {
		hs = []HostInfo{}
	}
	return hs, nil
}

// RunAPI is the hub's run-scoped operations for the run launcher and the
// park hook.
func (c *Client) RunAPI() HubRunAPI { return runAPI{c} }

type runAPI struct{ c *Client }

// Hub field limits (PeerResultPost). A step is never cut: the hub hashes
// the text it receives, and the hook parks no longer step (maxStepRunes).
const maxSummaryRunes = 4096

func (a runAPI) Park(ctx context.Context, p ParkPost) error {
	_, err := a.c.Park(ctx, p)
	return err
}

func (a runAPI) PostResult(ctx context.Context, p ResultPost) error {
	if p.Outcome != RunDone && p.Outcome != RunFailed {
		return fmt.Errorf("a %s run has no result to post", p.Outcome)
	}
	_, err := a.c.PostResult(ctx, p)
	return err
}

func truncRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// Ack acknowledges every message up to seq for this instance's host.
func (c *Client) Ack(ctx context.Context, instance string, seq int64) error {
	return c.do(ctx, http.MethodPost, "/peer/ack", map[string]any{"seq": seq, "instance": instance}, nil)
}

// Inbox lists the unread messages addressed to the caller's host.
func (c *Client) Inbox(ctx context.Context) ([]Message, error) {
	var ms []Message
	return ms, c.do(ctx, http.MethodGet, "/peer/inbox", nil, &ms)
}

// Activity is the hub's read-only view of recent requests and messages
// across every host. Items are kept raw so the CLI prints them in the API's
// own shapes (PeerRequest, PeerMessage) without dropping fields.
type Activity struct {
	Requests []json.RawMessage `json:"requests"`
	Messages []json.RawMessage `json:"messages"`
}

// ListFiltered returns recent requests (filtered by state and/or host when
// set) and messages, each newest first. limit <= 0 leaves the hub's default.
func (c *Client) ListFiltered(ctx context.Context, limit int, state, host string) (Activity, error) {
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if state != "" {
		q.Set("state", state)
	}
	if host != "" {
		q.Set("host", host)
	}
	path := "/peer/list"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var a Activity
	if err := c.do(ctx, http.MethodGet, path, nil, &a); err != nil {
		return Activity{}, err
	}
	if a.Requests == nil {
		a.Requests = []json.RawMessage{}
	}
	if a.Messages == nil {
		a.Messages = []json.RawMessage{}
	}
	return a, nil
}

// Read returns one message and marks it read when the caller is its target.
func (c *Client) Read(ctx context.Context, sender, id string) (Message, error) {
	var m Message
	return m, c.do(ctx, http.MethodGet, "/peer/messages/"+url.PathEscape(sender)+"/"+url.PathEscape(id), nil, &m)
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	return c.doWith(ctx, method, path, nil, body, out)
}

// doWith is do with extra headers.
func (c *Client) doWith(ctx context.Context, method, path string, hdr http.Header, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	resp, err := c.send(ctx, method, path, hdr, rd)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return readProblem(resp)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decoding hub answer to %s %s: %w", method, path, err)
	}
	return nil
}

// send issues one request; a transport failure is an UnreachableError.
func (c *Client) send(ctx context.Context, method, path string, hdr http.Header, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/api"+path, body)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, application/problem+json, text/event-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, &UnreachableError{Hub: c.base, Err: err}
	}
	return resp, nil
}

func readProblem(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	p := &Problem{}
	if json.Unmarshal(raw, p) != nil || p.Code == "" {
		p = &Problem{Code: "http_" + fmt.Sprint(resp.StatusCode), Title: http.StatusText(resp.StatusCode)}
	}
	if p.Status == 0 {
		p.Status = resp.StatusCode
	}
	return p
}

// NewID returns a random URL-safe message id (22 characters), generated once
// before the first attempt so a retry replays instead of sending twice.
func NewID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails (crypto/rand panics instead)
	return base64.RawURLEncoding.EncodeToString(b)
}
