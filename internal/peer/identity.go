package peer

import (
	"context"
	"fmt"
	"slices"

	"github.com/ogglord/homelab-peer/internal/peerdata"
)

// CapName is the tailnet ACL grant capability the hub reads.
const CapName = peerdata.CapName

// CapEntry is one value of the peer capability, from one ACL grant: a role,
// or (legacy) a host and its kinds. A grant's "secrets" member (secret
// handover, removed) is ignored.
type CapEntry struct {
	Role  string `json:"role,omitempty"`
	Host  string `json:"host,omitempty"`
	Kinds []Kind `json:"kinds,omitempty"`
}

// Caller is a tailnet node as the hub sees it: the host it speaks for, its
// role and what it may send. It comes from the connection, never from a
// request.
type Caller struct {
	Node  string
	Host  string
	Role  string // peerdata.RoleTrusted or RoleLimited
	User  string // the owner's login, for an untagged node
	Kinds []Kind // sorted, unique, known kinds only
}

// May reports whether c may send messages of kind k.
func (c Caller) May(k Kind) bool { return slices.Contains(c.Kinds, k) }

// Identity identifies the caller behind a connection's remote address. It
// returns ErrUnknownCaller when the address is not a tailnet node it can
// resolve, and ErrNoCapability when the node carries no usable peer
// capability.
type Identity interface {
	Identify(ctx context.Context, remoteAddr string) (Caller, error)
}

// CallerFromCaps resolves one node's capability entries (peerdata.Resolve):
// a role gives every kind, and the node speaks for its machine name; legacy
// entries give the host they name and their known kinds.
func CallerFromCaps(node string, entries []CapEntry) (Caller, error) {
	shared := make([]peerdata.CapEntry, len(entries))
	for i, e := range entries {
		shared[i].Role, shared[i].Host = e.Role, e.Host
		for _, k := range e.Kinds {
			shared[i].Kinds = append(shared[i].Kinds, string(k))
		}
	}
	p, err := peerdata.Resolve(node, shared)
	if err != nil {
		return Caller{}, fmt.Errorf("%w: %w", ErrNoCapability, err)
	}
	c := Caller{Node: node, Host: p.Host, Role: p.Role}
	if !p.Legacy {
		c.Kinds = []Kind{KindRequest, KindResult, KindStatus}
	}
	for _, k := range p.Kinds {
		if validKind(Kind(k)) {
			c.Kinds = append(c.Kinds, Kind(k))
		}
	}
	return c, nil
}

type callerKey struct{}

func withCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

func callerFrom(ctx context.Context) (Caller, bool) {
	c, ok := ctx.Value(callerKey{}).(Caller)
	return c, ok
}
