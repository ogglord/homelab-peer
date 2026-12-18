// Package peerdata holds what the hub (internal/peer) and the hosts
// (internal/peerclient) must agree on for the data plane
// (docs/p2p-data-plane.md): how a node's peer capability entries combine,
// and the rules and limits of a file sent with a request. It imports nothing
// of either side, so the static peer binary may use it.
package peerdata

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// CapName is the tailnet grant capability both the hub and a receiving host
// read from WhoIs: the hub for grants towards itself, a host for grants
// towards that host.
const CapName = "ogglord.com/cap/peer"

// Roles a capability entry may give a node (docs/peer-hub-tailnet-identity.md).
// The policy maps tags and the owner's user to a role; the node's tailnet
// machine name is the host it speaks for.
const (
	// RoleTrusted may do everything peer offers.
	RoleTrusted = "trusted"
	// RoleLimited's threads park on every call outside the target's allow
	// list, it sends no files with its requests, and it pushes only result
	// files (to trusted hosts, which the policy enforces).
	RoleLimited = "limited"
)

// KindDeliver is the legacy capability kind that let a node push files to a
// host's data port. The hub ignores it.
const KindDeliver = "deliver"

// CapEntry is one value of the peer capability, from one grant: a role, or
// (legacy, until the policy names roles) a host and its kinds.
type CapEntry struct {
	Role  string   `json:"role,omitempty"`
	Host  string   `json:"host,omitempty"`
	Kinds []string `json:"kinds,omitempty"`
}

// MaxHost is the longest host name.
const MaxHost = 64

// ErrNoCapability is a node with no usable peer capability entries.
var ErrNoCapability = errors.New("no usable peer capability")

// Peer is who a node is to peer, from its capability entries.
type Peer struct {
	Host string
	Role string
	// Legacy: the entries named a host and kinds, not a role.
	Legacy bool
	Kinds  []string // legacy entries only
}

// Resolve says which host node (its tailnet machine name) speaks for and its
// role. Every role entry must give the same, known role. A node with no role
// entry falls back to the legacy entries (Combine), whose host
// "homeassistant" is limited and every other host trusted.
func Resolve(node string, entries []CapEntry) (Peer, error) {
	var role string
	for _, e := range entries {
		switch {
		case e.Role == "":
			continue
		case e.Role != RoleTrusted && e.Role != RoleLimited:
			return Peer{}, fmt.Errorf("%w: unknown role %q", ErrNoCapability, e.Role)
		case role != "" && role != e.Role:
			return Peer{}, fmt.Errorf("%w: entries give different roles", ErrNoCapability)
		}
		role = e.Role
	}
	if role != "" {
		if node == "" || len(node) > MaxHost {
			return Peer{}, fmt.Errorf("%w: no valid machine name", ErrNoCapability)
		}
		return Peer{Host: node, Role: role}, nil
	}
	host, kinds, err := Combine(entries)
	if err != nil {
		return Peer{}, fmt.Errorf("%w: %w", ErrNoCapability, err)
	}
	role = RoleTrusted
	if host == "homeassistant" {
		role = RoleLimited
	}
	return Peer{Host: host, Role: role, Legacy: true, Kinds: kinds}, nil
}

// HostName is a node's machine name from WhoIs: its MagicDNS base name, else
// the first label of its FQDN.
func HostName(computedName, fqdn string) string {
	if n := strings.TrimSuffix(computedName, "."); n != "" {
		return n
	}
	n, _, _ := strings.Cut(fqdn, ".")
	return n
}

// Combine unions the legacy capability entries of one node: every entry must
// name the same host. It returns that host and the sorted, unique kinds;
// unknown kinds are kept (each side drops what it does not use).
func Combine(entries []CapEntry) (host string, kinds []string, err error) {
	if len(entries) == 0 {
		return "", nil, ErrNoCapability
	}
	for _, e := range entries {
		switch {
		case e.Host == "" || len(e.Host) > MaxHost:
			return "", nil, errors.New("an entry names no valid host")
		case host != "" && host != e.Host:
			return "", nil, errors.New("entries name different hosts")
		}
		host = e.Host
		kinds = append(kinds, e.Kinds...)
	}
	slices.Sort(kinds)
	return host, slices.Compact(kinds), nil
}

// DataPort is the port of every host's data listener.
const DataPort = 7791

// Limits of the files of one request (docs/p2p-data-plane.md, section 5).
const (
	MaxFileSize   = 32 << 20
	MaxFiles      = 16
	MaxFilesTotal = 64 << 20
	MaxFileName   = 128
)

// File is one file of a message as the hub records it: the sender's name for
// it, its size and the lowercase hex SHA-256 of its bytes.
type File struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// ValidFileName reports whether name may name a received file: 1 to 128
// bytes of UTF-8, no path separator, no control or format character (bidi
// overrides, line and paragraph separators), not . or .. The receiver uses
// it as one path component, and the run's prompt lists it.
func ValidFileName(name string) bool {
	if name == "" || len(name) > MaxFileName || !utf8.ValidString(name) || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool {
		return r == '/' || r == '\\' || unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
	})
}

// ValidSHA256 reports whether s is 64 lowercase hex digits.
func ValidSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// CheckFiles checks a message's file list against the limits: at most 16
// files, each 0 to 32 MiB with a valid name and hash, unique names and
// hashes (a file is addressed by its hash), at most 64 MiB together. The
// error text is fixed and safe to show.
func CheckFiles(files []File) error {
	if len(files) > MaxFiles {
		return errors.New("at most 16 files per request")
	}
	var total int64
	names := map[string]bool{}
	hashes := map[string]bool{}
	for _, f := range files {
		switch {
		case !ValidFileName(f.Name):
			return errors.New("a file name must be 1 to 128 bytes of UTF-8 without /, \\ or control characters, and not . or ..")
		case f.Size < 0 || f.Size > MaxFileSize:
			return errors.New("a file must be at most 32 MiB")
		case !ValidSHA256(f.SHA256):
			return errors.New("a file's sha256 must be 64 lowercase hex digits")
		case names[strings.ToLower(f.Name)]:
			return errors.New("file names must be unique in a request")
		case hashes[f.SHA256]:
			return errors.New("the same file content is attached twice")
		}
		// Case-folded: macOS file systems ignore case.
		names[strings.ToLower(f.Name)], hashes[f.SHA256] = true, true
		total += f.Size
	}
	if total > MaxFilesTotal {
		return errors.New("a request's files must be at most 64 MiB together")
	}
	return nil
}
