package peer

import (
	"context"
	"fmt"

	"github.com/ogglord/homelab-peer/internal/peerdata"
)

// CapName is the tailnet ACL grant capability the hub reads.
const CapName = peerdata.CapName

// CapEntry is one value of the peer capability, from one ACL grant.
type CapEntry = peerdata.CapEntry

// Caller is a tailnet node as the hub sees it: the host it speaks for and
// its role. It comes from the connection, never from a request.
type Caller struct {
	Node string
	Host string
	Role string // peerdata.RoleTrusted or RoleLimited
	User string // the owner's login, for an untagged node
}

// Identity identifies the caller behind a connection's remote address. It
// returns ErrUnknownCaller when the address is not a tailnet node it can
// resolve, and ErrNoCapability when the node carries no usable peer
// capability.
type Identity interface {
	Identify(ctx context.Context, remoteAddr string) (Caller, error)
}

// CallerFromCaps resolves one node's capability entries (peerdata.Resolve):
// the node speaks for its machine name, in the role its entries give.
func CallerFromCaps(node string, entries []CapEntry) (Caller, error) {
	p, err := peerdata.Resolve(node, entries)
	if err != nil {
		return Caller{}, fmt.Errorf("%w: %w", ErrNoCapability, err)
	}
	return Caller{Node: node, Host: p.Host, Role: p.Role}, nil
}

type callerKey struct{}

func withCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

func callerFrom(ctx context.Context) (Caller, bool) {
	c, ok := ctx.Value(callerKey{}).(Caller)
	return c, ok
}
