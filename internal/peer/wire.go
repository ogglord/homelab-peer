package peer

import (
	"time"

	"github.com/ogglord/homelab-peer/internal/peerdata"
)

// Wire types of the agent operations.

type helloBody struct {
	Instance                string    `json:"instance"`
	StartedAt               time.Time `json:"started_at"`
	Runs                    []string  `json:"runs,omitempty"`
	GateUnverified          bool      `json:"gate_unverified,omitempty"`
	SupportsRequireApproval bool      `json:"supports_require_approval,omitempty"`
	Version                 string    `json:"version,omitempty"`
	Description             string    `json:"description,omitempty"`
	DataAddr                string    `json:"data_addr,omitempty"`
	Data                    DataCaps  `json:"data"`
}

type identityJSON struct {
	Node string `json:"node"`
	Host string `json:"host"`
	Role string `json:"role"`
	// shortcut: every kind, for the doctor of CLIs before roles; drop once every host runs a newer CLI.
	Kinds    []Kind   `json:"kinds"`
	Cancel   []string `json:"cancel"`
	DataAddr string   `json:"data_addr,omitempty"`
}

type sendBody struct {
	ID              string `json:"id"`
	Kind            Kind   `json:"kind"`
	Sender          string `json:"sender,omitempty"`
	Target          string `json:"target"`
	Phase           Phase  `json:"phase,omitempty"`
	Body            string `json:"body,omitempty"`
	RequestID       string `json:"request_id,omitempty"`
	Text            string `json:"text,omitempty"`
	Repo            string `json:"repo,omitempty"`
	RequireApproval bool   `json:"require_approval,omitempty"`
	// Files go with a request: name, size and sha256 each (docs/p2p-data-plane.md).
	Files []peerdata.File `json:"files,omitempty"`
}

type fileReportBody struct {
	ThreadID string `json:"thread_id"`
	Seq      int64  `json:"seq"`
	SHA256   string `json:"sha256"`
	State    string `json:"state"`
}

type fileJSON struct {
	Name   string    `json:"name"`
	Size   int64     `json:"size"`
	SHA256 string    `json:"sha256"`
	State  FileState `json:"state"`
}

type sendResultJSON struct {
	ID       string       `json:"id"`
	Kind     Kind         `json:"kind"`
	Outcome  OutcomeState `json:"outcome"`
	Replayed bool         `json:"replayed"`
	Seq      *int64       `json:"seq,omitempty"`
}

type ackBody struct {
	Instance string `json:"instance"`
	Seq      int64  `json:"seq"`
}

type claimBody struct {
	Attempt    int64  `json:"attempt"`
	Instance   string `json:"instance"`
	RequestID  string `json:"request_id"`
	HasSession bool   `json:"has_session,omitempty"`
}

type claimThreadJSON struct {
	NewMessages []threadMessageJSON `json:"new_messages,omitempty"`
	History     []threadMessageJSON `json:"history,omitempty"`
}

type claimResultJSON struct {
	Request          requestJSON     `json:"request"`
	RunToken         string          `json:"run_token"`
	RemainingUSD     float64         `json:"remaining_usd"`
	RemainingSeconds int64           `json:"remaining_seconds"`
	ApprovedStepHash string          `json:"approved_step_hash,omitempty"`
	ApprovedStepText string          `json:"approved_step_text,omitempty"`
	LimitApproved    bool            `json:"limit_approved,omitempty"`
	DeniedReason     string          `json:"denied_reason,omitempty"`
	DeniedStep       string          `json:"denied_step,omitempty"`
	Thread           claimThreadJSON `json:"thread"`
}

type replyBody struct {
	Text string `json:"text"`
}

type replyResultJSON struct {
	Request requestJSON       `json:"request"`
	Message threadMessageJSON `json:"message"`
}

type threadReadBody struct {
	Attempt  int64  `json:"attempt"`
	Instance string `json:"instance"`
	RunToken string `json:"run_token"`
}

type threadMessageJSON struct {
	Seq         int64        `json:"seq"`
	Side        ThreadSide   `json:"side"`
	Text        string       `json:"text"`
	TurnOutcome *TurnOutcome `json:"turn_outcome,omitempty"`
	TurnReason  *FailReason  `json:"turn_reason,omitempty"`
	CreatedAt   time.Time    `json:"created_at"`
	DeliveredAt *time.Time   `json:"delivered_at,omitempty"`
	ReadAt      *time.Time   `json:"read_at,omitempty"`
	Files       []fileJSON   `json:"files,omitempty"`
}

type parkBody struct {
	Attempt     int64    `json:"attempt"`
	Instance    string   `json:"instance"`
	Kind        ParkKind `json:"kind,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	RequestID   string   `json:"request_id"`
	RunToken    string   `json:"run_token"`
	SpentUSD    float64  `json:"spent_usd,omitempty"`
	Step        string   `json:"step,omitempty"`
	StepHash    string   `json:"step_hash,omitempty"` // ignored: the hub hashes the step it stores
	Tool        string   `json:"tool,omitempty"`
	UsedSeconds int64    `json:"used_seconds,omitempty"`
	Grantable   bool     `json:"grantable,omitempty"` // the untrusted-sender rule parked it (grant.go)
}

type resultPostBody struct {
	Attempt     int64           `json:"attempt"`
	Instance    string          `json:"instance"`
	Outcome     TurnOutcome     `json:"outcome"`
	Reason      FailReason      `json:"reason,omitempty"`
	RequestID   string          `json:"request_id"`
	SpentUSD    float64         `json:"spent_usd,omitempty"`
	Summary     string          `json:"summary,omitempty"`
	UsedSeconds int64           `json:"used_seconds,omitempty"`
	Files       []peerdata.File `json:"files,omitempty"`
}

type resultAckJSON struct {
	Discarded bool        `json:"discarded"`
	Request   requestJSON `json:"request"`
}

type messageJSON struct {
	Seq       int64     `json:"seq"`
	ID        string    `json:"id"`
	Kind      Kind      `json:"kind"`
	Sender    string    `json:"sender"`
	Target    string    `json:"target"`
	Phase     *Phase    `json:"phase"`
	Body      *string   `json:"body"`
	RequestID *string   `json:"request_id"`
	CreatedAt time.Time `json:"created_at"`
	Delivered bool      `json:"delivered"`
	Read      bool      `json:"read"`
}

type requestJSON struct {
	ID               string       `json:"id"`
	Sender           string       `json:"sender"`
	Target           string       `json:"target"`
	Text             string       `json:"text"`
	Repo             *string      `json:"repo,omitempty"`
	State            RequestState `json:"state"`
	Attempt          int64        `json:"attempt"`
	Turn             int64        `json:"turn"`
	Instance         *string      `json:"instance"`
	ApprovalCycles   int64        `json:"approval_cycles"`
	Tool             *string      `json:"tool"`
	Step             *string      `json:"step"`
	StepHash         *string      `json:"step_hash"`
	Summary          *string      `json:"summary"`
	Reason           *FailReason  `json:"reason"`
	LastTurnOutcome  *TurnOutcome `json:"last_turn_outcome,omitempty"`
	ClosedReason     *string      `json:"closed_reason,omitempty"`
	CreatedAt        time.Time    `json:"created_at"`
	UpdatedAt        time.Time    `json:"updated_at"`
	DeliveredAt      *time.Time   `json:"delivered_at"`
	ClaimedAt        *time.Time   `json:"claimed_at"`
	ExpiresAt        *time.Time   `json:"expires_at"`
	ClosesAt         *time.Time   `json:"closes_at,omitempty"`
	NotifiedAt       *time.Time   `json:"notified_at"`
	ParentID         *string      `json:"parent_id"`
	ParkKind         *ParkKind    `json:"park_kind"`
	Fingerprint      *string      `json:"fingerprint"`
	ParkReason       *string      `json:"park_reason"`
	PromptID         *string      `json:"prompt_id"`
	SpentUSD         float64      `json:"spent_usd"`
	UsedSeconds      int64        `json:"used_seconds"`
	AllowanceUSD     float64      `json:"allowance_usd"`
	AllowanceSeconds int64        `json:"allowance_seconds"`
	// Granted: the thread holds a whole-thread approval (docs/threads.md);
	// a listener's runs of it then skip the untrusted-sender rule.
	Granted      bool    `json:"granted,omitempty"`
	GrantedScope *string `json:"granted_scope,omitempty"`
	// RequireApproval: the thread parks on every call outside the allow
	// list even when its sender is trusted, until approved whole.
	RequireApproval bool                `json:"require_approval,omitempty"`
	MessageCount    int                 `json:"message_count,omitempty"`
	Messages        []threadMessageJSON `json:"messages,omitempty"`
}

// requestFrameJSON is a pushed turn (SSE event: request). Step authorization
// is never carried on the frame: Claim returns it explicitly and consumes it.
type requestFrameJSON struct {
	ID             string       `json:"id"`
	Sender         string       `json:"sender"`
	Target         string       `json:"target"`
	Text           string       `json:"text"`
	Repo           *string      `json:"repo,omitempty"`
	State          RequestState `json:"state"`
	Attempt        int64        `json:"attempt"`
	Turn           int64        `json:"turn"`
	ApprovalCycles int64        `json:"approval_cycles"`
	ParentID       *string      `json:"parent_id"`
	CreatedAt      time.Time    `json:"created_at"`
	ExpiresAt      time.Time    `json:"expires_at"`
}

type activityJSON struct {
	Requests []requestJSON `json:"requests"`
	Messages []messageJSON `json:"messages"`
}

type requestDetailJSON struct {
	Request  requestJSON   `json:"request"`
	Messages []messageJSON `json:"messages"`
}

// PeerHostJSON is a peer host as GET /peer/hosts reports it.
type PeerHostJSON struct {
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

// HostJSON is a peer host as the operator sees it.
type HostJSON struct {
	Name              string    `json:"name"`
	Instance          string    `json:"instance"`
	InstanceStartedAt time.Time `json:"instance_started_at"`
	LastSeenAt        time.Time `json:"last_seen_at"`
	AckedSeq          int64     `json:"acked_seq"`
	GateUnverified    bool      `json:"gate_unverified,omitempty"`
	Version           string    `json:"version,omitempty"`
	VersionState      string    `json:"version_state,omitempty"`
	DataAddr          string    `json:"data_addr,omitempty"`
	Data              DataCaps  `json:"data"`
}

// HubJSON is the hub's state for the operator (peer-hub status).
type HubJSON struct {
	State   HubState   `json:"state"`
	Detail  string     `json:"detail"`
	Node    string     `json:"node"`
	Version string     `json:"version"`
	IPs     []string   `json:"ips"`
	Hosts   []HostJSON `json:"hosts"`
}

// ApproverJSON is the enrolled phone as the enrolment and admin
// listeners show it.
type ApproverJSON struct {
	KeyID      string    `json:"key_id"`
	Name       string    `json:"name"`
	EnrolledAt time.Time `json:"enrolled_at"`
}

// ApproverStateJSON answers GET /api/peer/approvers: the phone, or null.
type ApproverStateJSON struct {
	Approver *ApproverJSON `json:"approver"`
}

type enrolBody struct {
	Code      string `json:"code"`
	KeyID     string `json:"key_id"`
	Name      string `json:"name"`
	PublicKey string `json:"public_key"`
}

// ApproverCodeJSON is a minted enrolment code.
type ApproverCodeJSON struct {
	Code      string    `json:"code"`
	Link      string    `json:"link"`
	ExpiresAt time.Time `json:"expires_at"`
}

func messageOut(m Message) messageJSON {
	out := messageJSON{
		Seq: m.Seq, ID: m.ID, Kind: m.Kind, Sender: m.Sender, Target: m.Target,
		Body: optional(m.Body), RequestID: optional(m.RequestID), CreatedAt: m.CreatedAt,
		Delivered: m.Delivered, Read: m.Read,
	}
	if m.Phase != "" {
		p := m.Phase
		out.Phase = &p
	}
	return out
}

func messagesOut(ms []Message) []messageJSON {
	out := make([]messageJSON, 0, len(ms))
	for _, m := range ms {
		out = append(out, messageOut(m))
	}
	return out
}

func threadMessageOut(m ThreadMessage) threadMessageJSON {
	out := threadMessageJSON{
		Seq: m.Seq, Side: m.Side, Text: m.Text, CreatedAt: m.CreatedAt,
		DeliveredAt: timeOut(m.DeliveredAt), ReadAt: timeOut(m.ReadAt),
	}
	for _, f := range m.Files {
		out.Files = append(out.Files, fileJSON{Name: f.Name, Size: f.Size, SHA256: f.SHA256, State: f.State})
	}
	if m.TurnOutcome != "" {
		o := m.TurnOutcome
		out.TurnOutcome = &o
	}
	if m.TurnReason != "" {
		r := m.TurnReason
		out.TurnReason = &r
	}
	return out
}

func threadMessagesOut(ms []ThreadMessage) []threadMessageJSON {
	if len(ms) == 0 {
		return nil
	}
	out := make([]threadMessageJSON, 0, len(ms))
	for _, m := range ms {
		out = append(out, threadMessageOut(m))
	}
	return out
}

func requestOut(r Request) requestJSON {
	out := requestJSON{
		ID: r.ID, Sender: r.Sender, Target: r.Target, Text: r.Text, Repo: optional(r.Repo),
		State: r.State, Attempt: r.Attempt, Turn: r.Turn, Instance: optional(r.Instance),
		ApprovalCycles: r.ApprovalCycles, Tool: optional(r.Tool), Step: optional(r.Step), StepHash: optional(r.StepHash),
		Summary: optional(r.Summary), ClosedReason: optional(r.ClosedReason),
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		DeliveredAt: timeOut(r.DeliveredAt), ClaimedAt: timeOut(r.ClaimedAt),
		ExpiresAt: timeOut(r.DeadlineAt), ClosesAt: timeOut(r.ClosesAt),
		NotifiedAt: timeOut(r.NotifiedAt), ParentID: optional(r.ParentID), Fingerprint: optional(r.Fingerprint),
		ParkReason: optional(r.ParkReason), PromptID: optional(r.PromptID),
		SpentUSD: r.SpentUSD, UsedSeconds: r.UsedSeconds, AllowanceUSD: r.AllowanceUSD, AllowanceSeconds: r.AllowanceSeconds,
		Granted: r.Granted(), GrantedScope: optional(r.GrantedScope), RequireApproval: r.RequireApproval,
		MessageCount: r.MessageCount, Messages: threadMessagesOut(r.Messages),
	}
	if r.ParkKind != "" {
		k := r.ParkKind
		out.ParkKind = &k
	}
	if r.Reason != "" {
		rr := r.Reason
		out.Reason = &rr
	}
	if r.LastTurnOutcome != "" {
		o := r.LastTurnOutcome
		out.LastTurnOutcome = &o
	}
	return out
}

func requestsOut(rs []Request) []requestJSON {
	out := make([]requestJSON, 0, len(rs))
	for _, r := range rs {
		out = append(out, requestOut(r))
	}
	return out
}

func frameOut(r Request) requestFrameJSON {
	return requestFrameJSON{
		ID: r.ID, Sender: r.Sender, Target: r.Target, Text: r.Text, Repo: optional(r.Repo),
		State: r.State, Attempt: r.Attempt, Turn: r.Turn, ApprovalCycles: r.ApprovalCycles,
		ParentID: optional(r.ParentID), CreatedAt: r.CreatedAt, ExpiresAt: r.DeadlineAt,
	}
}

func identityOut(c Caller, cancel []string, dataAddr string) identityJSON {
	if cancel == nil {
		cancel = []string{}
	}
	return identityJSON{Node: c.Node, Host: c.Host, Role: c.Role, Kinds: []Kind{KindRequest, KindResult, KindStatus}, Cancel: cancel, DataAddr: dataAddr}
}

func timeOut(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
