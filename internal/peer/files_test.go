package peer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ogglord/homelab-peer/internal/peerdata"
)

var (
	fileA = peerdata.File{Name: "report.log", Size: 5, SHA256: sha("hello")}
	fileB = peerdata.File{Name: "b.txt", Size: 1, SHA256: sha("b")}
)

const (
	senderAddr   = "100.64.0.1"
	receiverAddr = "100.64.0.2"
)

// helloReceiver says hello for c as a listener that receives files.
func (h *hub) helloReceiver(t *testing.T, c Caller, inst string) {
	t.Helper()
	if _, err := h.svc.Hello(context.Background(), c, HelloIn{
		Instance: inst, StartedAt: t0, SupportsRequireApproval: true, ConnAddr: receiverAddr,
		Data: DataCaps{Receive: true, Port: peerdata.DataPort, Features: []string{FeatureFiles, FeatureResults}},
	}); err != nil {
		t.Fatal(err)
	}
}

// connect says hello for c and attaches a stream, so the hub sees its
// listener connected; it returns the stream's live channel.
func (h *hub) connect(t *testing.T, c Caller, inst string, receiver bool) *sub {
	t.Helper()
	ctx := context.Background()
	if receiver {
		h.helloReceiver(t, c, inst)
	} else if _, err := h.svc.Hello(ctx, c, HelloIn{Instance: inst, StartedAt: t0, ConnAddr: senderAddr}); err != nil {
		t.Fatal(err)
	}
	sb, err := h.svc.Subscribe(ctx, c, inst, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sb.Close)
	return sb.sub
}

// fileFrames drains s's live channel and returns its file events.
func fileFrames(s *sub) []FileFrame {
	var out []FileFrame
	for {
		select {
		case it := <-s.ch:
			if it.file != nil {
				out = append(out, *it.file)
			}
		default:
			return out
		}
	}
}

// sendFiles sends request id from homelab to target with files and checks
// it waits for them.
func (h *hub) sendFiles(t *testing.T, id, target string, files ...peerdata.File) {
	t.Helper()
	if _, err := h.svc.Send(context.Background(), homelab, Send{ID: id, Kind: KindRequest, Target: target, Text: "look at this", Files: files}); err != nil {
		t.Fatalf("send %s with files: %v", id, err)
	}
	if r := h.req(t, id); r.State != ReqReceiving {
		t.Fatalf("send %s with files: state %s, want receiving", id, r.State)
	}
}

func (h *hub) report(t *testing.T, c Caller, id string, f peerdata.File, state string) {
	t.Helper()
	if err := h.svc.ReportFile(context.Background(), c, FileReport{ThreadID: id, Seq: 1, SHA256: f.SHA256, State: state}); err != nil {
		t.Fatalf("report %s %s: %v", f.Name, state, err)
	}
}

func TestSendWithFilesIsCheckedAndOffered(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, _ := reqHub(t)
	send := func(id string, files ...peerdata.File) error {
		_, err := h.svc.Send(ctx, homelab, Send{ID: id, Kind: KindRequest, Target: haCaller.Host, Text: "x", Files: files})
		return err
	}

	// The target has not said it receives files.
	h.hello(t, haCaller, haInst)
	if err := send("r0", fileA); !errors.Is(err, ErrFilesUnsupported) {
		t.Fatalf("send to a listener without files: %v", err)
	}
	// The sender's own listener, which pushes, is not connected.
	rx := h.connect(t, haCaller, haInst, true)
	if err := send("r0", fileA); !errors.Is(err, ErrNoFilePusher) {
		t.Fatalf("send without the sender's listener: %v", err)
	}
	tx := h.connect(t, homelab, "homelab-1", false)
	for name, files := range map[string][]peerdata.File{
		"bad name":   {{Name: "../x", Size: 1, SHA256: fileA.SHA256}},
		"bad hash":   {{Name: "x", Size: 1, SHA256: strings.ToUpper(fileA.SHA256)}},
		"too big":    {{Name: "x", Size: peerdata.MaxFileSize + 1, SHA256: fileA.SHA256}},
		"same name":  {fileA, {Name: fileA.Name, Size: 1, SHA256: fileB.SHA256}},
		"same bytes": {fileA, {Name: "copy", Size: fileA.Size, SHA256: fileA.SHA256}},
	} {
		var inv invalidError
		if err := send("r0", files...); !errors.As(err, &inv) {
			t.Errorf("%s: %v, want invalid", name, err)
		}
	}
	if _, err := h.svc.Send(ctx, homelab, Send{ID: "r0", Kind: KindRequest, Target: homelab.Host, Text: "x", Files: []peerdata.File{fileA}}); err == nil {
		t.Error("files to the sender's own host were accepted")
	}

	h.sendFiles(t, "r1", haCaller.Host, fileA, fileB)
	if _, err := h.svc.Claim(ctx, haCaller, "r1", 0, haInst, false); !errors.Is(err, ErrNotClaimable) {
		t.Fatalf("claim while receiving: %v", err)
	}
	msgs := h.tmsgs(t, "r1")
	if len(msgs) != 1 || len(msgs[0].Files) != 2 || msgs[0].Files[0].State != FilePending {
		t.Fatalf("message 1 files: %+v", msgs)
	}
	want := FileFrame{
		ThreadID: "r1", Seq: 1, Name: fileA.Name, Size: fileA.Size, SHA256: fileA.SHA256,
		From: homelab.Host, FromAddr: senderAddr, To: haCaller.Host, ToAddr: receiverAddr + ":7791",
		ExpiresAt: t0.Add(QueueTTL),
	}
	is := func(f FileFrame) bool {
		ok := f.ExpiresAt.Equal(want.ExpiresAt)
		f.ExpiresAt = want.ExpiresAt
		return ok && f == want
	}
	for side, s := range map[string]*sub{"receiver": rx, "pusher": tx} {
		frames := fileFrames(s)
		if len(frames) != 2 || !is(frames[0]) && !is(frames[1]) {
			t.Errorf("%s frames: %+v", side, frames)
		}
	}

	// A reconnecting receiver is offered its pending files again.
	rx2 := h.connect(t, haCaller, haInst, true)
	rctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go func() {
		_ = (&Subscription{s: h.svc, sub: rx2}).Run(rctx, func(Message) error { return nil }, func(Request) error { return nil }, nil, nil)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for len(fileFrames(tx)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no release after the receiver reconnected")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestFileReportsMoveTheTurn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)
	h.connect(t, haCaller, haInst, true)
	tx := h.connect(t, homelab, "homelab-1", false)
	h.sendFiles(t, "r1", haCaller.Host, fileA, fileB)

	if err := h.svc.ReportFile(ctx, homelab, FileReport{ThreadID: "r1", Seq: 1, SHA256: fileA.SHA256, State: ReportReceived}); !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("received from the pusher: %v", err)
	}
	if err := h.svc.ReportFile(ctx, haCaller, FileReport{ThreadID: "r1", Seq: 1, SHA256: fileA.SHA256, State: ReportMissing}); !errors.Is(err, ErrNotPermitted) {
		t.Fatalf("missing from the receiver: %v", err)
	}
	if err := h.svc.ReportFile(ctx, haCaller, FileReport{ThreadID: "r1", Seq: 2, SHA256: fileA.SHA256, State: ReportReceived}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown file: %v", err)
	}
	h.report(t, haCaller, "r1", fileA, ReportReceived)
	if r := h.req(t, "r1"); r.State != ReqReceiving {
		t.Fatalf("one of two in: %s", r.State)
	}
	h.report(t, haCaller, "r1", fileB, ReportReceived)
	h.report(t, haCaller, "r1", fileB, ReportReceived) // a repeat changes nothing
	if r := h.req(t, "r1"); r.State != ReqWaiting || !r.DeadlineAt.Equal(t0.Add(QueueTTL)) {
		t.Fatalf("all in: %s, deadline %v", r.State, r.DeadlineAt)
	}
	co, err := h.svc.Claim(ctx, haCaller, "r1", 0, haInst, false)
	if err != nil {
		t.Fatal(err)
	}
	if fs := co.NewMessages[0].Files; len(fs) != 2 || fs[0].State != FileReceived || fs[1].State != FileReceived {
		t.Fatalf("claimed files: %+v", fs)
	}

	// A file that cannot arrive fails the turn; the thread stays open, and
	// both sides are told to drop its files.
	fileFrames(tx)
	h.sendFiles(t, "r2", haCaller.Host, fileA)
	fileFrames(tx)
	h.report(t, homelab, "r2", fileA, ReportMissing)
	r := h.req(t, "r2")
	if r.State != ReqIdle || r.LastTurnOutcome != TurnFailed || r.Reason != FailFileFailed || !strings.Contains(r.Summary, "report.log") {
		t.Fatalf("missing file: %+v", r)
	}
	if fr := fileFrames(tx); len(fr) != 1 || !fr[0].Drop {
		t.Fatalf("drop frames: %+v", fr)
	}
	h.report(t, haCaller, "r2", fileA, ReportReceived) // too late: nothing changes
	if r := h.req(t, "r2"); r.State != ReqIdle {
		t.Fatalf("late received: %s", r.State)
	}

	// Files that do not arrive in time expire the turn.
	h.sendFiles(t, "r3", haCaller.Host, fileA)
	clk.set(t0.Add(QueueTTL + time.Minute))
	if _, err := h.svc.Sweep(ctx, clk.now()); err != nil {
		t.Fatal(err)
	}
	if r := h.req(t, "r3"); r.State != ReqIdle || r.LastTurnOutcome != TurnExpired || !strings.Contains(r.Summary, "files did not all reach") {
		t.Fatalf("expired: %+v", r)
	}
}

// A target's result files go back to the starter: recorded with the
// target's message, announced to both for an hour, and never moving the
// thread. A starter that cannot receive them gets the text, and the target
// drops its copies.
func TestResultFilesGoToTheStarter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, clk := reqHub(t)
	ha := h.connect(t, haCaller, haInst, true)
	lab := h.connect(t, homelab, "homelab-1", true)
	post := func(id string, files ...peerdata.File) {
		t.Helper()
		if _, err := h.svc.Send(ctx, homelab, Send{ID: id, Kind: KindRequest, Target: haCaller.Host, Text: "make a report"}); err != nil {
			t.Fatal(err)
		}
		co, err := h.svc.Claim(ctx, haCaller, id, 0, haInst, false)
		if err != nil {
			t.Fatal(err)
		}
		fileFrames(ha)
		fileFrames(lab)
		if _, discarded, err := h.svc.PostResult(ctx, haCaller, ResultIn{ID: id, Instance: haInst, Attempt: co.Request.Attempt, Outcome: TurnDone, Summary: "here", Files: files}); err != nil || discarded {
			t.Fatalf("result with files: %v %v", err, discarded)
		}
	}
	post("r1", fileA)
	r, err := h.svc.Request(ctx, homelab, "r1")
	if err != nil {
		t.Fatal(err)
	}
	last := r.Messages[len(r.Messages)-1]
	if r.State != ReqIdle || last.Side != SideTarget || len(last.Files) != 1 || last.Files[0].State != FilePending {
		t.Fatalf("result files: %s %+v", r.State, last)
	}
	want := FileFrame{ThreadID: "r1", Seq: last.Seq, Name: fileA.Name, Size: fileA.Size, SHA256: fileA.SHA256,
		From: haCaller.Host, FromAddr: receiverAddr, To: homelab.Host, ToAddr: receiverAddr + ":7791",
		ExpiresAt: clk.now().Add(ResultFileTTL), Result: true}
	for _, s := range []*sub{ha, lab} {
		fr := fileFrames(s)
		if len(fr) != 1 || !fr[0].ExpiresAt.Equal(want.ExpiresAt) {
			t.Fatalf("result frames: %+v", fr)
		}
		fr[0].ExpiresAt = want.ExpiresAt
		if fr[0] != want {
			t.Fatalf("result frame = %+v, want %+v", fr[0], want)
		}
	}
	// Closing the thread does not drop them: they still go to the starter.
	if _, err := h.svc.Close(ctx, homelab, "r1"); err != nil {
		t.Fatal(err)
	}
	if fr := fileFrames(ha); slices.ContainsFunc(fr, func(f FileFrame) bool { return f.Drop }) {
		t.Fatalf("closing dropped result files: %+v", fr)
	}
	if err := h.svc.ReportFile(ctx, homelab, FileReport{ThreadID: "r1", Seq: last.Seq, SHA256: fileA.SHA256, State: ReportReceived}); err != nil {
		t.Fatal(err)
	}
	r, _ = h.svc.Request(ctx, homelab, "r1")
	if f := r.Messages[len(r.Messages)-1].Files[0]; f.State != FileReceived || r.State != ReqClosed {
		t.Fatalf("after received: %s %+v", r.State, f)
	}

	// After an hour a pending result file is no longer offered.
	post("r2", fileB)
	fileFrames(lab)
	clk.set(clk.now().Add(ResultFileTTL + time.Minute))
	h.svc.offerFiles(ctx, homelab.Host)
	if fr := fileFrames(lab); len(fr) != 0 {
		t.Fatalf("expired result offered: %+v", fr)
	}

	// A starter whose listener does not take results gets none.
	h.connect(t, homelab, "homelab-2", false)
	post("r3", fileB)
	r, _ = h.svc.Request(ctx, homelab, "r3")
	if f := r.Messages[len(r.Messages)-1].Files; len(f) != 1 || f[0].State != FileFailed {
		t.Fatalf("undeliverable result file: %+v", f)
	}
	if fr := fileFrames(ha); len(fr) != 1 || !fr[0].Drop || !fr[0].Result {
		t.Fatalf("target not told to drop: %+v", fr)
	}
}
