package peer

// Files with messages (docs/p2p-data-plane.md, phases 1 and 2). The hub
// records each file's name, size and SHA-256 with its message and never sees
// its bytes: it announces the file to the receiver's listener and releases it
// to the pusher's listener, which pushes it to the receiver's data port.
//
// A starter's files (phase 1) go to the target before its turn: once every
// one is reported received, the turn moves from receiving to waiting and is
// delivered as any other. A target's result files (phase 2) go back to the
// starter after the turn, for an hour; they never move the thread.

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/ogglord/homelab-peer/internal/peerdata"
	"github.com/ogglord/homelab-peer/internal/store"
)

// FileState is where one file is.
type FileState string

const (
	FilePending  FileState = "pending"
	FileReceived FileState = "received"
	FileFailed   FileState = "failed"
)

// Data features a listener's hello names: files when it receives a
// starter's files (it runs requests), results when it receives result files.
const (
	FeatureFiles   = "files"
	FeatureResults = "results"
)

// ResultFileTTL is how long a target's result files may take to reach the
// starter.
const ResultFileTTL = time.Hour

// File is one file of a starter message as the hub records it.
type File struct {
	Name   string
	Size   int64
	SHA256 string
	State  FileState
}

// Domain errors of files.
var (
	ErrFilesUnsupported = errors.New("peer: the target's listener does not receive files")
	ErrNoFilePusher     = errors.New("peer: this host's listener is not connected to push the files")
	ErrLimitedFiles     = errors.New("peer: a limited host sends no files with its requests")
)

// FileFrame is one file event on a listener's stream (event: file), sent to
// both the pusher (From) and the receiver (To). The receiver accepts a push of
// exactly this file from From at FromAddr until ExpiresAt; the pusher pushes
// it to ToAddr (ip:port, empty while the receiver's data port is unknown).
// Drop tells both to forget the file: the turn ended without it, or the
// receiver cannot take it. Result marks a target's result file, which the
// receiver keeps among its results instead of for a run.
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
	Result    bool      `json:"result,omitempty"`
}

// FileReport is a listener's report on one file: the receiver's received or
// hash_mismatch, the pusher's missing (its copy is gone) or refused (the
// receiver refused the pusher's capability).
type FileReport struct {
	ThreadID string
	Seq      int64
	SHA256   string
	State    string
}

// File report states.
const (
	ReportReceived     = "received"
	ReportHashMismatch = "hash_mismatch"
	ReportMissing      = "missing"
	ReportRefused      = "refused"
)

// receives reports whether host's current listener said it receives feature
// on its data port.
func (b *broker) receives(host, feature string) bool {
	_, _, addr, data := b.hostInfo(host)
	return addr != "" && data.Receive && data.Port > 0 && slices.Contains(data.Features, feature)
}

// checkSendFiles checks a request's files before it is stored.
func (s *Service) checkSendFiles(c Caller, in Send) error {
	if err := peerdata.CheckFiles(in.Files); err != nil {
		return invalid(err.Error())
	}
	switch {
	case c.Role == peerdata.RoleLimited:
		return ErrLimitedFiles
	case in.Target == c.Host:
		return invalid("a request with files must go to another host")
	case !s.broker.receives(in.Target, FeatureFiles):
		return ErrFilesUnsupported
	case !s.broker.connected(c.Host):
		return ErrNoFilePusher
	}
	return nil
}

// offerFiles announces and releases every pending file host pushes or
// receives: on a send with files, and whenever a listener's stream opens (its
// own frames, and the releases to the senders that waited for its address).
// Frames repeat; both sides keep one entry per file.
func (s *Service) offerFiles(ctx context.Context, host string) {
	rows, err := s.st.s.Queries().ListOpenPeerFilesForHost(ctx, store.ListOpenPeerFilesForHostParams{
		Host: host, ResultCutoff: s.now().Add(-ResultFileTTL).UnixMilli(),
	})
	if err != nil {
		s.log.Warn("peer: listing files to offer failed", "host", host, "error", err)
		return
	}
	for _, f := range rows {
		expires := timeFrom(f.DeadlineAt)
		if f.Result != 0 {
			expires = time.UnixMilli(f.CreatedAt).UTC().Add(ResultFileTTL)
		}
		fr := s.fileFrame(f.ThreadID, f.Seq, f.Name, f.Size, f.Sha256, f.FromHost, f.ToHost, expires)
		fr.Result = f.Result != 0
		s.broker.publishFile(fr)
	}
}

// dropFiles tells both sides to forget the starter's files of thread r: its
// receiving turn ended without them (failed, expired, closed or cancelled).
// Result files still go to the starter.
func (s *Service) dropFiles(ctx context.Context, r Request) {
	rows, err := s.st.s.Queries().ListThreadFiles(ctx, r.ID)
	if err != nil {
		s.log.Warn("peer: listing files to drop failed", "request_id", r.ID, "error", err)
		return
	}
	for _, f := range rows {
		if f.FromHost != r.Sender {
			continue
		}
		fr := s.fileFrame(f.ThreadID, f.Seq, f.Name, f.Size, f.Sha256, f.FromHost, f.ToHost, time.Time{})
		fr.Drop = true
		s.broker.publishFile(fr)
	}
}

// resultFilesTx records the target's result files with its message seq of
// thread r: pending when the starter's listener receives results, else
// failed at once (returned, so the target drops its copies).
func (s *Service) resultFilesTx(ctx context.Context, q *store.Queries, r Request, seq int64, files []peerdata.File, now time.Time) ([]FileFrame, error) {
	deliverable := s.broker.receives(r.Sender, FeatureResults)
	var drops []FileFrame
	for _, f := range files {
		state := FilePending
		if !deliverable {
			state = FileFailed
			fr := FileFrame{ThreadID: r.ID, Seq: seq, Name: f.Name, Size: f.Size, SHA256: f.SHA256, From: r.Target, To: r.Sender, Drop: true, Result: true}
			drops = append(drops, fr)
		}
		if err := q.InsertPeerFile(ctx, store.InsertPeerFileParams{
			ThreadID: r.ID, Seq: seq, Name: f.Name, Size: f.Size, Sha256: f.SHA256,
			FromHost: r.Target, ToHost: r.Sender, State: string(state), CreatedAt: now.UnixMilli(),
		}); err != nil {
			return nil, err
		}
	}
	return drops, nil
}

func (s *Service) fileFrame(thread string, seq int64, name string, size int64, sha, from, to string, expires time.Time) FileFrame {
	fr := FileFrame{
		ThreadID: thread, Seq: seq, Name: name, Size: size, SHA256: sha,
		From: from, FromAddr: s.broker.connAddr(from), To: to, ExpiresAt: expires,
	}
	if s.broker.receives(to, FeatureFiles) || s.broker.receives(to, FeatureResults) {
		_, _, addr, data := s.broker.hostInfo(to)
		fr.ToAddr = net.JoinHostPort(addr, strconv.Itoa(data.Port))
	}
	return fr
}

// ReportFile takes a listener's report on one file. received and
// hash_mismatch come from the file's receiver, missing and refused from its
// pusher. A file is pending until its first report; later ones change
// nothing. For a starter's files, the last one received moves the turn to
// waiting, and a failed one ends the turn failed (file_failed); the thread
// stays open. A result file's report changes only the file.
func (s *Service) ReportFile(ctx context.Context, c Caller, in FileReport) error {
	switch {
	case in.ThreadID == "" || len(in.ThreadID) > maxID:
		return invalid("thread_id must be 1 to 64 characters")
	case in.Seq < 1:
		return invalid("seq must be at least 1")
	case !peerdata.ValidSHA256(in.SHA256):
		return invalid("sha256 must be 64 lowercase hex digits")
	}
	var fromReceiver bool
	switch in.State {
	case ReportReceived, ReportHashMismatch:
		fromReceiver = true
	case ReportMissing, ReportRefused:
	default:
		return invalid("state must be received, hash_mismatch, missing or refused")
	}
	now := s.now()
	var rep transitionReport
	var changed bool
	var refused error
	err := s.publishing(func() (*Message, error) {
		var msg *Message
		err := s.st.tx(ctx, func(q *store.Queries) error {
			rep, changed, refused, msg = transitionReport{}, false, nil, nil
			f, err := q.GetPeerFile(ctx, store.GetPeerFileParams{ThreadID: in.ThreadID, Seq: in.Seq, Sha256: in.SHA256})
			switch {
			case errors.Is(err, sql.ErrNoRows):
				refused = ErrNotFound
				return nil
			case err != nil:
				return err
			case fromReceiver && f.ToHost != c.Host, !fromReceiver && f.FromHost != c.Host:
				refused = ErrNotPermitted
				return nil
			case FileState(f.State) != FilePending:
				return nil
			}
			r, _, err := getRequest(ctx, q, in.ThreadID)
			if err != nil {
				return err
			}
			key := store.SetPeerFileStateParams{ThreadID: f.ThreadID, Seq: f.Seq, Sha256: f.Sha256}
			if in.State == ReportReceived {
				key.State, key.ReceivedAt = string(FileReceived), msp(now)
				if _, err := q.SetPeerFileState(ctx, key); err != nil {
					return err
				}
				left, err := q.CountUnreceivedPeerFiles(ctx, r.ID)
				if err != nil || left > 0 || r.State != ReqReceiving {
					return err
				}
				n, err := q.MarkPeerThreadReceived(ctx, store.MarkPeerThreadReceivedParams{
					Now: now.UnixMilli(), ID: r.ID, FromStates: statesJSON(fromStates(trReceived)),
				})
				if err != nil || n != 1 {
					return err
				}
				updated, _, err := getRequest(ctx, q, r.ID)
				if err != nil {
					return err
				}
				rep, changed = transitionReport{from: r.State, to: updated.State, req: updated}, true
				return nil
			}
			key.State = string(FileFailed)
			if _, err := q.SetPeerFileState(ctx, key); err != nil {
				return err
			}
			if r.State != ReqReceiving || f.FromHost != r.Sender {
				return nil
			}
			won, updated, m, err := endTurnRowTx(ctx, q, fromStates(trFileFail), r, TurnEndSpec{
				ID: r.ID, Outcome: TurnFailed, Reason: FailFileFailed, MarkDelivered: true, Now: now,
				Summary: fileFailSummary(f.Name, f.FromHost, f.ToHost, in.State),
			})
			if err != nil || !won {
				return err
			}
			msg, rep, changed = m, transitionReport{from: r.State, to: updated.State, req: updated, turnOutcome: TurnFailed}, true
			return nil
		})
		return msg, err
	})
	if err != nil {
		return err
	}
	if refused != nil {
		return refused
	}
	s.changed(in.ThreadID)
	if changed {
		s.applyEffects(ctx, rep)
	}
	return nil
}

// fileFailSummary says why a file did not arrive; the name is the sender's.
func fileFailSummary(name, from, to, state string) string {
	switch state {
	case ReportHashMismatch:
		return Bounded("file "+strconv.Quote(name)+" reached "+to+" with other bytes than "+from+" announced; it was deleted", maxSummary)
	case ReportRefused:
		return Bounded(to+" refused "+from+"'s push of file "+strconv.Quote(name)+": the tailnet policy gives "+from+" no deliver capability towards "+to, maxSummary)
	}
	return Bounded(from+" no longer has file "+strconv.Quote(name)+" to push (its spool was emptied, e.g. by a reboot); send the request again", maxSummary)
}

// attachFilesTx sets each message's Files from peer_files.
func attachFilesTx(ctx context.Context, q *store.Queries, threadID string, msgs []ThreadMessage) ([]ThreadMessage, error) {
	if len(msgs) == 0 {
		return msgs, nil
	}
	rows, err := q.ListThreadFiles(ctx, threadID)
	if err != nil || len(rows) == 0 {
		return msgs, err
	}
	for i := range msgs {
		for _, f := range rows {
			if f.Seq == msgs[i].Seq {
				msgs[i].Files = append(msgs[i].Files, File{Name: f.Name, Size: f.Size, SHA256: f.Sha256, State: FileState(f.State)})
			}
		}
	}
	return msgs, nil
}
