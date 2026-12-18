package peer

import (
	"context"
	"net/netip"
	"slices"
	"time"
)

// A listener's hello reports the runs it still has; the hub judges listener
// loss from that report, never from a dropped connection, because the daemon
// restarts on every deploy that changes its config and runs must survive it.

// DataCaps is what a listener reports it can do on the data plane.
type DataCaps struct {
	Receive  bool     `json:"receive"`
	Port     int      `json:"port,omitempty"`
	Features []string `json:"features,omitempty"`
}

// HelloResult is the hub's answer to a hello.
type HelloResult struct {
	// Cancel lists the reported runs the hub no longer holds as running for
	// this instance; the listener stops them.
	Cancel []string
	// Lost lists the running requests this hello failed as listener_lost.
	Lost []string
	// DataAddr is the host's effective tailnet data address: the listener's
	// reported address if given, else the IP seen on its connection.
	DataAddr string
}

// HelloIn is a listener's hello. Runs is the lease report; GateUnverified
// says the approval gate failed its canary, so the listener claims nothing.
type HelloIn struct {
	Instance                string
	StartedAt               time.Time
	Runs                    []string
	GateUnverified          bool
	SupportsRequireApproval bool
	Version                 string   // the listener's build commit
	Description             string   // short line on what this host is for; "" when unset
	DataAddr                string   // optional tailnet IPv4 reported by the HA add-on's tailscaled
	ConnAddr                string   // the address the hello came from; the data address unless DataAddr is set
	Data                    DataCaps // data-plane capabilities reported by the listener
}

// Hello registers c's listener instance. The newest start wins: an instance
// older than the current one gets ErrSuperseded, a newer one replaces it and
// ends its stream. It also records the host's last contact and returns the
// host's delivered
// requests to the queue so the new stream replays them. While the current
// instance reports its gate unverified, the host's queued requests fail
// with gate_unverified instead (pushQueued).
func (s *Service) Hello(ctx context.Context, c Caller, in HelloIn) (HelloResult, error) {
	instance, startedAt, runs := in.Instance, in.StartedAt, in.Runs
	switch {
	case instance == "" || len(instance) > maxInstance:
		return HelloResult{}, invalid("instance must be 1 to 128 characters")
	case startedAt.IsZero():
		return HelloResult{}, invalid("started_at is required")
	case len(runs) > maxRuns:
		return HelloResult{}, invalid("at most 64 runs")
	}
	for _, id := range runs {
		if id == "" || len(id) > maxID {
			return HelloResult{}, invalid("run ids must be 1 to 64 characters")
		}
	}
	dataAddr := in.DataAddr
	if dataAddr != "" {
		if len(dataAddr) > 64 {
			return HelloResult{}, invalid("data_addr must be a valid IP address")
		}
		addr, err := netip.ParseAddr(dataAddr)
		if err != nil || addr.Zone() != "" {
			return HelloResult{}, invalid("data_addr must be a valid IP address")
		}
		dataAddr = addr.Unmap().String()
	} else {
		dataAddr = in.ConnAddr
	}
	data, err := validateDataCaps(in.Data)
	if err != nil {
		return HelloResult{}, err
	}
	receipt := s.now()
	ok, err := s.st.Hello(ctx, c.Host, instance, startedAt, receipt)
	if err != nil {
		return HelloResult{}, err
	}
	if !ok || !s.broker.setInstance(c.Host, instance, startedAt, in.GateUnverified, in.SupportsRequireApproval, in.Version, Bounded(in.Description, 200), dataAddr, in.ConnAddr, data) {
		return HelloResult{}, ErrSuperseded
	}

	res := HelloResult{DataAddr: dataAddr}
	if res.Lost, err = s.lease(ctx, c.Host, instance, runs, receipt); err != nil {
		return HelloResult{}, err
	}
	if res.Cancel, err = s.cancelList(ctx, c.Host, instance, runs); err != nil {
		return HelloResult{}, err
	}
	s.pushQueued(ctx, c.Host)
	return res, nil
}

func validateDataCaps(in DataCaps) (DataCaps, error) {
	if in.Port < 0 || in.Port > 65535 {
		return DataCaps{}, invalid("data.port must be 0 to 65535")
	}
	if len(in.Features) > 16 {
		return DataCaps{}, invalid("at most 16 data features")
	}
	var feats []string
	if len(in.Features) > 0 {
		feats = make([]string, 0, len(in.Features))
		for _, f := range in.Features {
			if !validFeatureName(f) {
				return DataCaps{}, invalid("data.features entries must be 1 to 32 lowercase letters, digits, '-' or '_'")
			}
			feats = append(feats, f)
		}
		slices.Sort(feats)
		feats = slices.Compact(feats)
	}
	return DataCaps{Receive: in.Receive, Port: in.Port, Features: feats}, nil
}

func validFeatureName(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// lease fails host's running requests that this instance does not hold
// (not reported, or claimed by another instance) once their claim is older
// than receipt minus LeaseGrace: a claim in flight is not yet in the report.
func (s *Service) lease(ctx context.Context, host, instance string, runs []string, receipt time.Time) ([]string, error) {
	running, err := s.st.RunningRequests(ctx, host)
	if err != nil {
		return nil, err
	}
	cutoff := receipt.Add(-LeaseGrace)
	var lost []string
	for _, r := range running {
		if r.Instance == instance && slices.Contains(runs, r.ID) {
			continue
		}
		if !r.ClaimedAt.Before(cutoff) {
			continue
		}
		spec := runTurnEnd(r, TurnFailed, FailListenerLost, receipt)
		spec.ClaimedBefore = &cutoff
		won, err := s.transitionEndTurn(ctx, trLose, spec)
		if err != nil {
			return nil, err
		}
		if won {
			s.log.Info("peer request failed: listener lost", "request_id", r.ID, "host", host)
			lost = append(lost, r.ID)
		}
	}
	return lost, nil
}

// cancelList is every reported run the hub does not hold as running for this
// instance. A reported request still queued for this host is a claim in
// flight and is not cancelled.
func (s *Service) cancelList(ctx context.Context, host, instance string, runs []string) ([]string, error) {
	cancel := []string{}
	for _, id := range runs {
		r, ok, err := s.st.Request(ctx, id)
		if err != nil {
			return nil, err
		}
		held := ok && r.Target == host && (r.State == ReqRunning || r.State == ReqParked) && r.Instance == instance
		pending := ok && r.Target == host && r.State.claimable()
		if !held && !pending {
			cancel = append(cancel, id)
		}
	}
	return cancel, nil
}

// Sweep handles thread and turn expiries due at now:
//  1. Open threads whose 7-day closes_at is due expire (stopping any running
//     turn and withdrawing any park).
//  2. Open turns whose deadline_at is due end: running turns fail with
//     timeout, queued/parked/approved turns expire (the thread stays open as
//     idle unless it is a child thread).
//
// Each is a compare-and-set on the due timestamp, so a transition that moved
// the thread first wins. It runs every SweepEvery and before every prune.
func (s *Service) Sweep(ctx context.Context, now time.Time) (int, error) {
	n := 0
	closing, err := s.st.ClosingThreads(ctx, now)
	if err != nil {
		return 0, err
	}
	for _, r := range closing {
		won, err := s.transitionExpireThread(ctx, r.ID, now)
		if err != nil {
			return n, err
		}
		if won {
			n++
		}
	}
	due, err := s.st.DueRequests(ctx, now)
	if err != nil {
		return n, err
	}
	if s.afterDue != nil {
		s.afterDue()
	}
	for _, r := range due {
		var tr transitionName
		var spec TurnEndSpec
		if r.State == ReqRunning {
			tr = trLose
			spec = runTurnEnd(r, TurnFailed, FailTimeout, now)
		} else {
			tr = trExpireTurn
			spec = TurnEndSpec{ID: r.ID, Outcome: TurnExpired, MarkDelivered: true, Now: now}
			if r.State == ReqReceiving {
				spec.Summary = "the starter's files did not all reach " + r.Target + " before the turn's deadline"
			}
		}
		spec.DueBy = &now
		won, err := s.transitionEndTurn(ctx, tr, spec)
		if err != nil {
			return n, err
		}
		if won {
			n++
		}
	}
	return n, nil
}

// loseSilentHosts fails the running requests of every host none of whose
// listeners has been connected for ListenerLostAfter (since the hub started,
// for a host not seen since).
func (s *Service) loseSilentHosts(ctx context.Context, now time.Time) (int, error) {
	hosts, err := s.st.RunningHosts(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, h := range hosts {
		last, connected := s.broker.contact(h)
		if connected {
			continue
		}
		if last.IsZero() {
			last = s.started
		}
		if now.Sub(last) < ListenerLostAfter {
			continue
		}
		running, err := s.st.RunningRequests(ctx, h)
		if err != nil {
			return n, err
		}
		for _, r := range running {
			won, err := s.transitionEndTurn(ctx, trLose, runTurnEnd(r, TurnFailed, FailListenerLost, now))
			if err != nil {
				return n, err
			}
			if won {
				s.log.Info("peer request failed: no listener", "request_id", r.ID, "host", h)
				n++
			}
		}
	}
	return n, nil
}

// requeueStale returns delivered requests nobody claimed within ClaimTimeout
// to the queue and pushes them again.
func (s *Service) requeueStale(ctx context.Context, now time.Time) error {
	hosts, err := s.st.Requeue(ctx, "", fromStates(trRequeue), now.Add(-ClaimTimeout), now)
	if err != nil {
		return err
	}
	slices.Sort(hosts)
	for _, h := range slices.Compact(hosts) {
		s.pushQueued(ctx, h)
	}
	return nil
}

// Pruner deletes what is past retention (store.Store.Prune).
type Pruner func(ctx context.Context, now time.Time) error

// Run sweeps every SweepEvery until ctx ends, and once an hour, after the
// sweep, runs prune (nil: none). Failures are logged.
func (s *Service) Run(ctx context.Context, prune Pruner) {
	t := time.NewTicker(SweepEvery)
	defer t.Stop()
	var lastPrune time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := s.now()
		if _, err := s.Sweep(ctx, now); err != nil {
			s.log.Warn("peer expiry sweep failed", "error", err)
		}
		if _, err := s.loseSilentHosts(ctx, now); err != nil {
			s.log.Warn("peer listener-loss check failed", "error", err)
		}
		if err := s.requeueStale(ctx, now); err != nil {
			s.log.Warn("peer requeue of unclaimed requests failed", "error", err)
		}
		if err := s.SweepApprovals(ctx, now); err != nil {
			s.log.Warn("peer approval sweep failed", "error", err)
		}
		if prune != nil && now.Sub(lastPrune) >= time.Hour {
			lastPrune = now
			if err := prune(ctx, now); err != nil {
				s.log.Warn("peer prune failed", "error", err)
			}
		}
	}
}
