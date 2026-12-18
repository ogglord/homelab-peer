package peer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ogglord/homelab-peer/internal/peerdata"
	"github.com/ogglord/homelab-peer/internal/store"
)

// hub is a Service on a real SQLite store, with its log captured.
type hub struct {
	svc    *Service
	st     *store.Store
	dbPath string
	logs   *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) Bytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return bytes.Clone(s.b.Bytes())
}

func newHub(t *testing.T) *hub {
	t.Helper()
	st, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return wrapHub(st, "")
}

func newDiskHub(t *testing.T) *hub {
	t.Helper()
	p := filepath.Join(t.TempDir(), "peer.db")
	st, err := store.Open(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return wrapHub(st, p)
}

func wrapHub(st *store.Store, dbPath string) *hub {
	logs := &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := New(Config{Hostname: "homelab-hub", Heartbeat: time.Hour, EnrolURL: "https://peer.example" + ApproverPath}, st, log)
	return &hub{svc: svc, st: st, dbPath: dbPath, logs: logs}
}

func (h *hub) log() *slog.Logger { return slog.New(slog.NewJSONHandler(h.logs, nil)) }

// dbBytes is the database file plus its write-ahead log, as on disk.
func (h *hub) dbBytes(t *testing.T) []byte {
	t.Helper()
	var all []byte
	for _, p := range []string{h.dbPath, h.dbPath + "-wal"} {
		b, err := os.ReadFile(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		all = append(all, b...)
	}
	return all
}

func caller(host string, kinds []Kind) Caller {
	c, err := CallerFromCaps(host+"-node", []CapEntry{{Host: host, Kinds: kinds}})
	if err != nil {
		panic(err)
	}
	return c
}

// roleCaller is node with a role capability: it speaks for its name.
func roleCaller(node, role string) Caller {
	c, err := CallerFromCaps(node, []CapEntry{{Role: role}})
	if err != nil {
		panic(err)
	}
	return c
}

var (
	allKinds   = []Kind{KindRequest, KindResult, KindStatus}
	homelab    = caller("homelab", allKinds)
	haCaller   = caller("homeassistant", []Kind{KindResult, KindStatus})
	statusOnly = caller("laptop", []Kind{KindStatus})
)

func status(id, target string) Send {
	return Send{ID: id, Kind: KindStatus, Target: target, Phase: "progress", Body: "working on " + id}
}

func TestCallerFromCapsUnionsGrants(t *testing.T) {
	t.Parallel()
	c, err := CallerFromCaps("ha", []CapEntry{
		{Host: "homeassistant", Kinds: []Kind{KindStatus}},
		{Host: "homeassistant", Kinds: []Kind{KindResult, "secret", "bogus"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Kinds, []Kind{KindResult, KindStatus}) {
		t.Errorf("kinds = %v; secret and unknown kinds are dropped", c.Kinds)
	}

	for name, entries := range map[string][]CapEntry{
		"none":            nil,
		"different hosts": {{Host: "a", Kinds: allKinds}, {Host: "b"}},
		"no host":         {{Kinds: allKinds}},
	} {
		if _, err := CallerFromCaps("n", entries); !errors.Is(err, ErrNoCapability) {
			t.Errorf("%s: err = %v, want ErrNoCapability", name, err)
		}
	}
}

// A role gives every kind, whichever role; a limited host's threads require
// approval and carry no files.
func TestRoleCaller(t *testing.T) {
	t.Parallel()
	for _, role := range []string{peerdata.RoleTrusted, peerdata.RoleLimited} {
		if c := roleCaller("macbook", role); c.Host != "macbook" || c.Role != role || !slices.Equal(c.Kinds, allKinds) {
			t.Errorf("%s caller = %+v", role, c)
		}
	}
	h, _ := reqHub(t)
	ctx := context.Background()
	ha := roleCaller("homeassistant", peerdata.RoleLimited)
	if _, err := h.svc.Send(ctx, ha, Send{ID: "lim1", Kind: KindRequest, Target: "homelab", Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if r := h.req(t, "lim1"); !r.RequireApproval {
		t.Fatalf("a limited host's thread: %+v", r)
	}
	f := peerdata.File{Name: "a", Size: 1, SHA256: strings.Repeat("a", 64)}
	if _, err := h.svc.Send(ctx, ha, Send{ID: "lim2", Kind: KindRequest, Target: "homelab", Text: "x", Files: []peerdata.File{f}}); !errors.Is(err, ErrLimitedFiles) {
		t.Fatalf("a limited host's files: %v", err)
	}
	// A run of its thread starts children that require approval too.
	h.hello(t, homelab, labInst)
	co, err := h.svc.Claim(ctx, homelab, "lim1", 0, labInst, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Send(ctx, homelab, Send{ID: "lim-child", Kind: KindRequest, Target: "devbox", Text: "y", RunToken: co.RunToken}); err != nil {
		t.Fatal(err)
	}
	if !h.req(t, "lim-child").RequireApproval {
		t.Fatal("a limited host's grandchild runs unparked")
	}
	// A limited node does not continue a thread its name started as trusted.
	if _, err := h.svc.Send(ctx, roleCaller("macbook", peerdata.RoleTrusted), Send{ID: "tm", Kind: KindRequest, Target: "homelab", Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.svc.Reply(ctx, roleCaller("macbook", peerdata.RoleLimited), "tm", "more", ""); !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("limited reply on a trusted thread: %v", err)
	}
}

func TestStatusRetryHasNoSecondEffect(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHub(t)
	first, err := h.svc.Send(ctx, homelab, status("s1", "homeassistant"))
	if err != nil || first.State != OutcomeStored || first.Seq == 0 || first.Replayed {
		t.Fatalf("first send = %+v, %v", first, err)
	}
	again, err := h.svc.Send(ctx, homelab, status("s1", "homeassistant"))
	if err != nil || !again.Replayed || again.Seq != first.Seq || again.State != OutcomeStored {
		t.Fatalf("retry = %+v, %v; want the first outcome replayed", again, err)
	}
	if ms, _ := h.svc.Messages(ctx, 10); len(ms) != 1 {
		t.Fatalf("messages after retry = %d, want 1", len(ms))
	}
	if _, err := h.svc.Send(ctx, homelab, status("s1", "laptop")); !errors.Is(err, ErrConflict) {
		t.Fatalf("same id, other target: err = %v, want ErrConflict", err)
	}
}

func TestStatusValidation(t *testing.T) {
	t.Parallel()
	h := newHub(t)
	for name, in := range map[string]Send{
		"no phase":     {ID: "a", Kind: KindStatus, Target: "x"},
		"bad phase":    {ID: "a", Kind: KindStatus, Target: "x", Phase: "sleeping"},
		"no id":        {Kind: KindStatus, Target: "x", Phase: "info"},
		"no target":    {ID: "a", Kind: KindStatus, Phase: "info"},
		"long body":    {ID: "a", Kind: KindStatus, Target: "x", Phase: "info", Body: string(make([]byte, maxBody+1))},
		"carries text": {ID: "a", Kind: KindStatus, Target: "x", Phase: "info", Text: "x"},
	} {
		var inv invalidError
		if _, err := h.svc.Send(context.Background(), homelab, in); !errors.As(err, &inv) {
			t.Errorf("%s: err = %v, want invalid", name, err)
		}
	}
	if _, err := h.svc.Send(context.Background(), homelab, Send{ID: "a", Kind: "secret", Target: "x"}); !errors.Is(err, ErrNotPermitted) {
		t.Errorf("secret kind: err = %v, want ErrNotPermitted", err)
	}
}
