// Package approvals connects the peer hub's approval rounds to Hemma: the
// Prompter sends a prompt for every park, and the Poller long-polls the
// phones' signed decisions, hands each to the peer service (which verifies
// and applies it in one transaction), and reports the outcome.
package approvals

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/ogglord/homelab-peer/internal/hemma"
	"github.com/ogglord/homelab-peer/internal/peer"
)

// MetaCursor is the store meta key for the last decisions cursor processed.
const MetaCursor = "hemma_decision_cursor"

const (
	// DefaultWait is how long the hub holds a decisions poll (its cap).
	DefaultWait = 25 * time.Second
	minBackoff  = time.Second
	maxBackoff  = time.Minute
)

// Hub is the peer service: applying a signed decision.
type Hub interface {
	ApplyDecision(ctx context.Context, d hemma.Decision) (peer.Request, error)
}

// Meta is the runtime store's meta table.
type Meta interface {
	Meta(ctx context.Context, key string) (string, bool, error)
	SetMeta(ctx context.Context, key, value string) error
}

// Poller fetches and applies decisions.
type Poller struct {
	Client *hemma.Client
	Hub    Hub
	Meta   Meta
	// Wait is how long each poll lets the hub hold; DefaultWait in Run
	// when zero.
	Wait time.Duration
	Log  *slog.Logger
}

// Run polls until ctx ends, backing off (1 s doubling to 1 min) while
// polls fail.
func (p *Poller) Run(ctx context.Context) {
	if p.Wait == 0 {
		p.Wait = DefaultWait
	}
	var backoff time.Duration
	for ctx.Err() == nil {
		err := p.poll(ctx)
		if err == nil {
			backoff = 0
			continue
		}
		if ctx.Err() != nil {
			return
		}
		backoff = nextBackoff(backoff)
		p.log().Warn("hemma: decisions poll failed", "error", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
	}
}

func nextBackoff(d time.Duration) time.Duration {
	if d == 0 {
		return minBackoff
	}
	return min(2*d, maxBackoff)
}

// poll fetches the decisions after the stored cursor, handles each, and
// stores the new cursor only once all of them were handled: a failure
// leaves the cursor, and the hub hands the batch out again.
func (p *Poller) poll(ctx context.Context) error {
	after, err := p.cursor(ctx)
	if err != nil {
		return err
	}
	batch, err := p.Client.Decisions(ctx, after, p.Wait)
	if err != nil {
		return err
	}
	for _, d := range batch.Decisions {
		if err := p.handle(ctx, d); err != nil {
			return err
		}
	}
	if batch.Cursor == after {
		return nil
	}
	return p.Meta.SetMeta(ctx, MetaCursor, strconv.FormatInt(batch.Cursor, 10))
}

func (p *Poller) cursor(ctx context.Context) (int64, error) {
	v, ok, err := p.Meta.Meta(ctx, MetaCursor)
	if err != nil || !ok {
		return 0, err
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		p.log().Warn("hemma: stored decisions cursor is not a number; starting over", "value", v)
		return 0, nil
	}
	return n, nil
}

// handle applies and reports one decision. An error (the store, or a state
// report that may succeed later) leaves it to be handled again.
func (p *Poller) handle(ctx context.Context, d hemma.Decision) error {
	state, note, err := p.decide(ctx, d)
	if err != nil {
		return err
	}
	if state == hemma.StateRefused {
		p.log().Info("hemma: decision refused", "request_id", d.Request, "round", d.Round, "approval_id", d.ID, "note", note)
	}
	err = p.Client.PostState(ctx, d.ID, state, note)
	var se *hemma.StatusError
	if errors.As(err, &se) && se.Status >= 400 && se.Status < 500 && se.Status != http.StatusTooManyRequests {
		// The hub will not take this report, now or later (409 already
		// counts as reported).
		p.log().Warn("hemma: approval state not taken", "approval_id", d.ID, "state", state, "error", err)
		return nil
	}
	return err
}

// decide hands d to the peer hub and maps its answer to the state to report.
func (p *Poller) decide(ctx context.Context, d hemma.Decision) (state, note string, err error) {
	_, err = p.Hub.ApplyDecision(ctx, d)
	var refused peer.DecisionRefused
	if errors.As(err, &refused) {
		return hemma.StateRefused, string(refused), nil
	}
	if err != nil {
		return "", "", err
	}
	return hemma.StateApplied, "", nil
}

func (p *Poller) log() *slog.Logger {
	if p.Log == nil {
		return slog.Default()
	}
	return p.Log
}
