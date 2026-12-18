package peerclient

// Files with messages (docs/p2p-data-plane.md, phases 1 and 2), on the
// hosts.
//
// `peer send request --file` copies each file into this host's spool and
// sends its name, size and SHA-256 with the request. The hub announces the
// file to the target's listener and releases it to this host's listener,
// which pushes it to the target's data port: PUT /v1/files/<thread>/<seq>/
// <sha256> on the target's tailnet address, port 7791. Nothing else listens,
// and the port takes only writes. The receiver checks every connection with
// WhoIs and the deliver capability the tailnet policy gives the caller
// towards it, and accepts only the exact bytes the hub announced from that
// host, into a quarantine folder under names it makes up. The claim moves
// them into the run's directory.
//
// A run's result files go the other way (phase 2): the run leaves them in
// .peer/out/ of its directory, the listener copies them into its spool and
// posts them with the result, and the starter's listener keeps what it
// receives under ResultsDir, where `peer wait` and `peer show` find them.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ogglord/homelab-peer/internal/peerdata"
)

// Limits of one host (docs/p2p-data-plane.md, section 5); the Home
// Assistant add-on takes lower ones (Limits).
// shortcut: fixed values, not the listener's config; make them flags when
// another host needs its own.
const (
	maxSpool = 256 << 20 // all held files waiting to be pushed
	// shortcut: one quarantine limit for all senders, so one sender can
	// fill it until its threads end; give each sender a share if a host
	// that is not the owner's ever gets deliver.
	maxQuarantine      = 512 << 20 // received files not yet used
	minMemAvailable    = 1 << 30   // a spool copy on tmpfs must leave this
	maxPushesIn        = 4
	maxPushesInPerHost = 2
	maxPushesOut       = 2
	stallTimeout       = 30 * time.Second
	minRate            = 256 << 10 // bytes per second on average, after stallTimeout
	missingGrace       = time.Minute
	spoolMaxAge        = 25 * time.Hour             // the 24 h queue window and an hour
	quarantineMaxAge   = 7*24*time.Hour + time.Hour // the 7-day thread and an hour
	partMaxAge         = time.Hour
	resultSpoolMaxAge  = 2 * time.Hour // a result file's hour to arrive, and an hour
	janitorEvery       = 10 * time.Minute
	pushRetryMin       = time.Second
	pushRetryMax       = time.Minute
	dataReadHeader     = 10 * time.Second
	dataMaxHeaderBytes = 8 << 10
)

// ResultsDir is where a listener keeps the result files it received:
// <dir>/<thread>/<seq>/<name>, $XDG_DATA_HOME/peer/results or
// ~/.local/share/peer/results.
func ResultsDir() (string, error) {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "peer", "results"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "peer", "results"), nil
}

// ResultPath is where result file name of message seq of thread is kept.
func ResultPath(dir, thread string, seq int64, name string) string {
	return filepath.Join(dir, runDirName(thread), strconv.FormatInt(seq, 10), name)
}

// ResultFileTTL is how long a result file may take to reach the starter
// (the hub's ResultFileTTL).
const ResultFileTTL = time.Hour

// ResultFile returns the path of a received result file in dir, once it has
// the bytes the target sent; ok is false otherwise. With out set, it copies
// the file there first (a new file named f.Name) and returns that path.
// The results folder is the user's: it is read through os.Root, so a link
// there cannot lead outside it, and the bytes are checked against the hash.
func ResultFile(dir, thread string, seq int64, f FileInfo, out string) (path string, ok bool, err error) {
	if !peerdata.ValidFileName(f.Name) || !peerdata.ValidSHA256(f.SHA256) {
		return "", false, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", false, nil
	}
	defer root.Close()
	rel := filepath.Join(runDirName(thread), strconv.FormatInt(seq, 10), f.Name)
	in, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", false, nil
	}
	defer in.Close()
	if st, err := in.Stat(); err != nil || !st.Mode().IsRegular() {
		return "", false, nil
	}
	var dst *os.File
	var w io.Writer = io.Discard
	if out != "" {
		if err := os.MkdirAll(out, 0o755); err != nil {
			return "", false, err
		}
		if dst, err = os.OpenFile(filepath.Join(out, f.Name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644); err != nil {
			return "", false, err
		}
		w = dst
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(w, h), io.LimitReader(in, peerdata.MaxFileSize+1))
	good := err == nil && hex.EncodeToString(h.Sum(nil)) == f.SHA256
	if dst != nil {
		if cerr := dst.Close(); err == nil {
			err = cerr
		}
		if !good {
			_ = os.Remove(dst.Name())
		}
	}
	if !good {
		return "", false, err
	}
	if dst != nil {
		return dst.Name(), true, nil
	}
	return filepath.Join(dir, rel), true, nil
}

// SpoolDir is where `peer send --file` and finished runs leave copies and
// this host's listener pushes them from: $PEER_SPOOL_DIR when set (the Home
// Assistant add-on keeps it on disk), else tmpfs on Linux
// ($XDG_RUNTIME_DIR/peer/spool, or /run/peer/spool as root), the user's
// temporary folder on macOS. The CLI and the listener must agree on it.
func SpoolDir() (string, error) {
	switch {
	case os.Getenv(EnvSpoolDir) != "":
		return os.Getenv(EnvSpoolDir), nil
	case runtime.GOOS == "darwin":
		return filepath.Join(os.TempDir(), "peer", "spool"), nil
	case os.Geteuid() == 0:
		return "/run/peer/spool", nil
	case os.Getenv("XDG_RUNTIME_DIR") != "":
		return filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "peer", "spool"), nil
	}
	return "", errors.New("no spool for files: XDG_RUNTIME_DIR is not set")
}

// EnvSpoolDir overrides SpoolDir.
const EnvSpoolDir = "PEER_SPOOL_DIR"

// lowOnMemory reports whether a spool copy of n bytes would leave less than
// minMemAvailable; only a tmpfs spool (the default on Linux) takes memory.
func lowOnMemory(n int64) (int64, bool) {
	if os.Getenv(EnvSpoolDir) != "" {
		return 0, false
	}
	avail, ok := memAvailable()
	return avail, ok && avail-n < minMemAvailable
}

// fileKey addresses one file of one message.
type fileKey struct {
	thread string
	seq    int64
	sha    string
}

func keyOf(f FileFrame) fileKey { return fileKey{f.ThreadID, f.Seq, f.SHA256} }

// fileName is a file's name in the spool and the quarantine, under its
// thread's directory: chosen here, never the sender's name.
func (k fileKey) fileName() string { return strconv.FormatInt(k.seq, 10) + "-" + k.sha }

// resultSpoolName is a new name for a result file's spool copy: the listener
// copies it before the hub numbers the message, so the name cannot carry the
// seq. Each copy gets its own name, so two turns sending the same bytes hold
// one copy each; a push reads any copy with the hash and removes the one it
// read, so the count stays right.
func resultSpoolName(sha string) string {
	return "r-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + sha
}

// resultCopies are the spool copies of result file f, oldest name first.
func (d *DataPlane) resultCopies(f FileFrame) []string {
	m, _ := filepath.Glob(filepath.Join(d.Spool, runDirName(f.ThreadID), "r-*-"+f.SHA256))
	slices.Sort(m)
	return m
}

// SpoolFiles copies paths into the spool for message 1 of request id and
// returns what the request carries. Each copy is read-only, so a later change
// to the path does not matter. It refuses, with the numbers, files that break
// the limits or would not fit. cleanup removes the copies (when the send
// fails).
func SpoolFiles(id string, paths []string) (files []peerdata.File, cleanup func(), err error) {
	cleanup = func() {}
	if len(paths) == 0 {
		return nil, cleanup, nil
	}
	spool, err := SpoolDir()
	if err != nil {
		return nil, cleanup, err
	}
	var total int64
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			return nil, cleanup, err
		}
		if !st.Mode().IsRegular() {
			return nil, cleanup, fmt.Errorf("%s is not a regular file", p)
		}
		if st.Size() > peerdata.MaxFileSize {
			return nil, cleanup, fmt.Errorf("%s is %d bytes; a file may be at most %d (32 MiB)", p, st.Size(), peerdata.MaxFileSize)
		}
		total += st.Size()
	}
	held, _ := dirSize(spool)
	if held+total > maxSpool {
		return nil, cleanup, fmt.Errorf("the spool holds %d bytes waiting to be pushed; %d more would pass its %d (256 MiB)", held, total, maxSpool)
	}
	if avail, low := lowOnMemory(total); low {
		return nil, cleanup, fmt.Errorf("only %d bytes of memory available; copying %d bytes into the spool would leave less than 1 GiB", avail, total)
	}
	dir := filepath.Join(spool, runDirName(id))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, cleanup, err
	}
	_ = os.Chmod(spool, 0o700)
	var made []string
	cleanup = func() {
		for _, p := range made {
			_ = os.Remove(p)
		}
		_ = os.Remove(dir)
	}
	for _, p := range paths {
		f, err := spoolCopy(p, dir)
		if err != nil {
			cleanup()
			return nil, func() {}, err
		}
		made = append(made, filepath.Join(dir, fileKey{id, 1, f.SHA256}.fileName()))
		files = append(files, f)
	}
	if err := peerdata.CheckFiles(files); err != nil {
		cleanup()
		return nil, func() {}, err
	}
	return files, cleanup, nil
}

// spoolCopy copies path into dir as 1-<sha256>, mode 0400, hashing the copy.
func spoolCopy(path, dir string) (peerdata.File, error) {
	in, err := os.Open(path)
	if err != nil {
		return peerdata.File{}, err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(dir, ".copy-*")
	if err != nil {
		return peerdata.File{}, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(in, peerdata.MaxFileSize+1))
	if err == nil {
		err = tmp.Close()
	} else {
		tmp.Close()
	}
	if err != nil {
		return peerdata.File{}, err
	}
	if n > peerdata.MaxFileSize {
		return peerdata.File{}, fmt.Errorf("%s grew past 32 MiB while it was copied", path)
	}
	f := peerdata.File{Name: filepath.Base(path), Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}
	if !peerdata.ValidFileName(f.Name) {
		return peerdata.File{}, fmt.Errorf("%q cannot be sent as a file name (1 to 128 bytes, no control characters)", f.Name)
	}
	if err := os.Chmod(tmp.Name(), 0o400); err != nil {
		return peerdata.File{}, err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, fileKey{seq: 1, sha: f.SHA256}.fileName())); err != nil {
		return peerdata.File{}, err
	}
	return f, nil
}

// DataPlane is a listener's part of the data plane: it pushes the files this
// host sends, and with Quarantine or Results set it receives files on its
// data port.
type DataPlane struct {
	Client *Client
	// Spool holds the copies `peer send --file` and finished runs left
	// (SpoolDir).
	Spool string
	// Quarantine, when set, receives a starter's files for this host's runs:
	// they wait there until a claim moves them into the run's directory.
	Quarantine string
	// Results, when set, receives the result files of the threads this host
	// started (ResultsDir).
	Results string
	// WhoIsSocket is the tailscaled socket to ask; "" finds the default.
	WhoIsSocket string
	// Loopback receives on 127.0.0.1 behind a userspace tailscaled that
	// passes tailnet connections there (the Home Assistant add-on's own
	// node, docs/p2p-data-plane.md section 3): its WhoIs names a caller by
	// the full 127.0.0.1:<port> it sees, and the data address is the one the
	// hello reports for that node.
	Loopback bool
	// Limits, when set, replaces the default limits.
	Limits *Limits
	Log    *slog.Logger

	mu        sync.Mutex
	ctx       context.Context
	host      string
	srv       *http.Server
	self      string                // on loopback, the node's own tailnet address
	expected  map[fileKey]FileFrame // what the hub announced to this host
	inflight  map[fileKey]int64     // pushes being received, with their size
	perHost   map[string]int
	pushes    map[fileKey]context.CancelFunc
	pushSlots chan struct{}
}

// Limits are what a host's data plane takes at once.
type Limits struct {
	Quarantine        int64 // bytes of received files not yet used
	PushesIn, PerHost int   // pushes received at once, and from one sender
	PushesOut         int   // pushes sent at once
}

// HALimits are the Home Assistant add-on's (docs/p2p-data-plane.md, section 5).
var HALimits = Limits{Quarantine: 128 << 20, PushesIn: 1, PerHost: 1, PushesOut: 1}

func (d *DataPlane) limits() Limits {
	if d.Limits != nil {
		return *d.Limits
	}
	return Limits{Quarantine: maxQuarantine, PushesIn: maxPushesIn, PerHost: maxPushesInPerHost, PushesOut: maxPushesOut}
}

// start runs the janitor until ctx ends; frames before start are ignored.
func (d *DataPlane) start(ctx context.Context) {
	d.mu.Lock()
	d.ctx = ctx
	d.expected, d.inflight, d.perHost = map[fileKey]FileFrame{}, map[fileKey]int64{}, map[string]int{}
	d.pushes = map[fileKey]context.CancelFunc{}
	d.pushSlots = make(chan struct{}, d.limits().PushesOut)
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	d.mu.Unlock()
	go func() {
		t := time.NewTicker(janitorEvery)
		defer t.Stop()
		for {
			d.janitor(time.Now())
			select {
			case <-ctx.Done():
				d.mu.Lock()
				if d.srv != nil {
					_ = d.srv.Close()
				}
				d.mu.Unlock()
				return
			case <-t.C:
			}
		}
	}()
}

// caps opens the data port, once, on this host's tailnet address as the hub
// sees it (on loopback, once the hello has a data address to report), and
// returns what the hello says: receive and its features when the port is
// open, nothing otherwise.
func (d *DataPlane) caps(ctx context.Context, helloAddr string) DataCaps {
	var features []string
	if d.Quarantine != "" {
		features = append(features, "files")
	}
	if d.Results != "" {
		features = append(features, "results")
	}
	if len(features) == 0 || d.Loopback && !IsTailnetIP(helloAddr) {
		return DataCaps{}
	}
	d.mu.Lock()
	d.self = helloAddr
	d.mu.Unlock()
	d.mu.Lock()
	open := d.srv != nil
	d.mu.Unlock()
	if !open {
		if err := d.listen(ctx); err != nil {
			d.Log.Warn("not receiving files: the data port did not open", "error", err)
			return DataCaps{}
		}
	}
	return DataCaps{Receive: true, Port: peerdata.DataPort, Features: features}
}

func (d *DataPlane) listen(ctx context.Context) error {
	// Never 0.0.0.0 or a LAN address: only the tailnet reaches the port.
	ip := netip.MustParseAddr("127.0.0.1")
	if !d.Loopback {
		id, err := d.Client.Identity(ctx)
		if err != nil {
			return err
		}
		if ip, err = netip.ParseAddr(id.DataAddr); err != nil || !ip.Is4() || !IsTailnetIP(id.DataAddr) {
			return fmt.Errorf("the hub sees this host at %q, not a tailnet IPv4 address", id.DataAddr)
		}
	}
	for _, dir := range []string{d.Quarantine, d.Results} {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(ip.String(), strconv.Itoa(peerdata.DataPort)))
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/files/{thread}/{seq}/{sha}", d.receive)
	mux.HandleFunc("/", http.NotFound)
	srv := &http.Server{
		Handler: mux, ReadHeaderTimeout: dataReadHeader, MaxHeaderBytes: dataMaxHeaderBytes,
		// A whole push at the slowest rate taken; a push in progress moves
		// its own deadline on each read.
		ReadTimeout: stallTimeout + peerdata.MaxFileSize/minRate*time.Second,
		IdleTimeout: stallTimeout, ErrorLog: slog.NewLogLogger(d.Log.Handler(), slog.LevelDebug),
	}
	d.mu.Lock()
	d.srv = srv
	d.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	d.Log.Info("receiving files", "addr", ln.Addr().String())
	return nil
}

// setHost records this host's name from the hello.
func (d *DataPlane) setHost(host string) {
	d.mu.Lock()
	d.host = host
	d.mu.Unlock()
}

// frame takes a file event from the hub.
func (d *DataPlane) frame(f FileFrame) {
	if len(f.ThreadID) == 0 || len(f.ThreadID) > 64 || f.Seq < 1 || !peerdata.ValidSHA256(f.SHA256) ||
		f.Size < 0 || f.Size > peerdata.MaxFileSize || !peerdata.ValidFileName(f.Name) {
		d.Log.Warn("ignoring a malformed file event", "thread", f.ThreadID)
		return
	}
	k := keyOf(f)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ctx == nil {
		return
	}
	if f.Drop {
		delete(d.expected, k)
		if cancel := d.pushes[k]; cancel != nil {
			cancel()
		}
		if f.From == d.host {
			_ = os.Remove(d.spoolPath(f))
		}
		if f.To == d.host && !f.Result && d.Quarantine != "" {
			_ = os.Remove(d.quarantinePath(k))
		}
		return
	}
	if root, rel := d.dest(f); f.To == d.host && root != "" {
		d.expected[k] = f
		go func() {
			if has(root, rel, f.SHA256) {
				// Received before the hub heard of it (a restart, the hub away).
				d.report(f, FileReceived)
			}
		}()
	}
	if f.From == d.host && f.ToAddr != "" && d.Spool != "" && d.pushes[k] == nil {
		ctx, cancel := context.WithCancel(d.ctx)
		d.pushes[k] = cancel
		go d.push(ctx, f)
	}
}

// spoolPath is the copy to push for f: a starter's file has one name, a
// result file any of its copies ("" when there is none).
func (d *DataPlane) spoolPath(f FileFrame) string {
	if f.Result {
		if c := d.resultCopies(f); len(c) > 0 {
			return c[0]
		}
		return filepath.Join(d.Spool, runDirName(f.ThreadID), "r-none-"+f.SHA256)
	}
	return filepath.Join(d.Spool, runDirName(f.ThreadID), keyOf(f).fileName())
}

// dest is where a received file goes: a root this listener owns and the
// path in it; "" when this listener does not receive f's kind.
func (d *DataPlane) dest(f FileFrame) (root, rel string) {
	if f.Result {
		if d.Results == "" {
			return "", ""
		}
		return d.Results, filepath.Join(runDirName(f.ThreadID), strconv.FormatInt(f.Seq, 10), f.Name)
	}
	if d.Quarantine == "" {
		return "", ""
	}
	return d.Quarantine, filepath.Join(runDirName(f.ThreadID), keyOf(f).fileName())
}

// has reports whether root holds rel with the bytes of sha.
func has(root, rel, sha string) bool {
	r, err := os.OpenRoot(root)
	if err != nil {
		return false
	}
	defer r.Close()
	got, err := hashIn(r, rel)
	return err == nil && got == sha
}

func (d *DataPlane) quarantinePath(k fileKey) string {
	return filepath.Join(d.Quarantine, runDirName(k.thread), k.fileName())
}

// report tells the hub about one file, retrying until it takes it or the
// file's turn has expired.
func (d *DataPlane) report(f FileFrame, state string) {
	wait := pushRetryMin
	for {
		err := d.Client.ReportFile(d.ctx, f.ThreadID, f.Seq, f.SHA256, state)
		var p *Problem
		if err == nil || errors.As(err, &p) && p.Status < 500 || d.ctx.Err() != nil || time.Now().After(f.ExpiresAt) {
			if err != nil {
				d.Log.Warn("reporting a file failed", "thread", f.ThreadID, "file", f.Name, "state", state, "error", err)
			}
			return
		}
		select {
		case <-d.ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, pushRetryMax)
	}
}

// receive is the data port's one operation.
func (d *DataPlane) receive(w http.ResponseWriter, r *http.Request) {
	k := fileKey{thread: r.PathValue("thread"), sha: r.PathValue("sha")}
	seq, err := strconv.ParseInt(r.PathValue("seq"), 10, 64)
	if err != nil || seq < 1 || k.thread == "" || len(k.thread) > 64 || !peerdata.ValidSHA256(k.sha) {
		http.NotFound(w, r)
		return
	}
	k.seq = seq
	// One push per connection: nothing waits on an idle or unread one.
	w.Header().Set("Connection", "close")
	who, err := whoIs(r.Context(), d.WhoIsSocket, r.RemoteAddr)
	if errors.Is(err, errUnknownPeer) {
		d.refuse(w, http.StatusForbidden, "not a tailnet node", r, err)
		return
	}
	if err != nil {
		d.refuse(w, http.StatusServiceUnavailable, "whois failed", r, err)
		return
	}
	p, err := who.sender()
	if err != nil {
		d.refuse(w, http.StatusForbidden, "no peer capability towards this host", r, err)
		return
	}
	host := p.Host
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	// On loopback the caller's own address is 127.0.0.1; the WhoIs above
	// named it by its port.
	ownsIP := d.Loopback || who.owns(ip)
	d.mu.Lock()
	self := d.self
	d.mu.Unlock()
	if d.Loopback && who.owns(self) {
		// The node itself (a local process through its proxy) is no sender.
		d.refuse(w, http.StatusForbidden, "the node itself", r, nil)
		return
	}

	d.mu.Lock()
	f, ok := d.expected[k]
	d.mu.Unlock()
	// One answer for anything not announced to this caller, so it learns
	// nothing about what is expected. A limited host pushes result files only.
	if !ok || f.From != host || !who.owns(f.FromAddr) || !ownsIP || time.Now().After(f.ExpiresAt) ||
		p.Role == peerdata.RoleLimited && !f.Result {
		d.refuse(w, http.StatusNotFound, "not announced for this caller", r, nil)
		return
	}
	root, rel := d.dest(f)
	here := r.ContentLength == f.Size && has(root, rel, f.SHA256) // hashed without the lock
	d.mu.Lock()
	var status int
	switch {
	case !hasKey2(d.expected, k):
		status = http.StatusNotFound // dropped while it was hashed
	case r.ContentLength != f.Size:
		status = http.StatusBadRequest
	case !hasKey(d.inflight, k) && here:
		status = http.StatusOK // already here: the pusher missed the answer
	case hasKey(d.inflight, k):
		status = http.StatusConflict
	case len(d.inflight) >= d.limits().PushesIn || d.perHost[host] >= d.limits().PerHost:
		status = http.StatusServiceUnavailable
	default:
		// shortcut: result files do not count; they stay until the janitor
		// takes them after quarantineMaxAge. Count them too if a host's
		// results ever fill its disk.
		used, _ := dirSize(d.Quarantine)
		if d.Loopback { // the box's /data holds its results too
			n, _ := dirSize(d.Results)
			used += n
		}
		for _, n := range d.inflight {
			used += n
		}
		if used+f.Size > d.limits().Quarantine {
			status = http.StatusInsufficientStorage
		}
	}
	if status != 0 {
		d.mu.Unlock()
		if status == http.StatusOK {
			w.WriteHeader(status)
			go d.report(f, FileReceived)
			return
		}
		d.refuse(w, status, "push not taken now", r, nil)
		return
	}
	d.inflight[k] = f.Size
	d.perHost[host]++
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.inflight, k)
		d.perHost[host]--
		d.mu.Unlock()
	}()

	got, err := d.write(w, r, f, root, rel)
	switch {
	case err != nil:
		d.refuse(w, http.StatusBadRequest, "transfer cut", r, err)
	case got != f.SHA256:
		d.Log.Warn("a pushed file had other bytes than announced; deleted", "thread", f.ThreadID, "file", f.Name, "from", host)
		w.WriteHeader(http.StatusUnprocessableEntity)
		go d.report(f, FileHashMismatch)
	default:
		d.Log.Info("file received", "thread", f.ThreadID, "seq", f.Seq, "file", f.Name, "bytes", f.Size, "from", host)
		w.WriteHeader(http.StatusOK)
		go d.report(f, FileReceived)
	}
}

func hasKey(m map[fileKey]int64, k fileKey) bool { _, ok := m[k]; return ok }

func hasKey2(m map[fileKey]FileFrame, k fileKey) bool { _, ok := m[k]; return ok }

func (d *DataPlane) refuse(w http.ResponseWriter, status int, why string, r *http.Request, err error) {
	d.Log.Warn("data port refused a push", "status", status, "why", why, "remote", r.RemoteAddr, "error", err)
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
}

// partDir holds the partial writes in a receive root.
const partDir = ".part"

// write receives the body into a new file in rootDir and renames
// it there once it is exactly f.Size bytes; it returns their hash. A wrong
// hash leaves nothing behind. A transfer that stalls for stallTimeout, or
// averages below minRate after that, is cut. All of it goes through
// os.Root: the results folder is the user's, and a link in it must not lead
// the write elsewhere.
func (d *DataPlane) write(w http.ResponseWriter, r *http.Request, f FileFrame, rootDir, rel string) (string, error) {
	if err := os.MkdirAll(rootDir, 0o700); err != nil { // removed while running
		return "", err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := root.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
		return "", err
	}
	if err := root.MkdirAll(partDir, 0o700); err != nil {
		return "", err
	}
	// Staged in a folder no thread's folder can be named (they never start
	// with a dot), under a name only this file has.
	part := filepath.Join(partDir, runDirName(f.ThreadID)+"-"+strconv.FormatInt(f.Seq, 10)+"-"+f.SHA256)
	_ = root.Remove(part) // a crashed receive's; this key is not in flight
	out, err := root.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	kept := false
	defer func() {
		out.Close()
		if !kept {
			_ = root.Remove(part)
		}
	}()
	rc := http.NewResponseController(w)
	h := sha256.New()
	buf := make([]byte, 64<<10)
	start := time.Now()
	var n int64
	body := io.LimitReader(r.Body, f.Size+1)
	for {
		_ = rc.SetReadDeadline(time.Now().Add(stallTimeout))
		m, rerr := body.Read(buf)
		if m > 0 {
			n += int64(m)
			if n > f.Size {
				return "", errors.New("more bytes than announced")
			}
			if _, err := out.Write(buf[:m]); err != nil {
				return "", err
			}
			h.Write(buf[:m])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
		if el := time.Since(start); el > stallTimeout && float64(n) < minRate*el.Seconds() {
			return "", fmt.Errorf("below %d bytes/s on average", minRate)
		}
	}
	if n != f.Size {
		return "", fmt.Errorf("%d of %d bytes", n, f.Size)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if sum != f.SHA256 {
		return sum, nil
	}
	if err := out.Sync(); err != nil {
		return "", err
	}
	_ = root.Remove(rel) // a link or a stale file there; never followed
	if err := root.Rename(part, rel); err != nil {
		return "", err
	}
	kept = true
	return sum, nil
}

// push pushes one released file until the receiver has it, the hub drops it,
// it can never arrive, or its turn expires. The copy goes in every case but a
// cancelled push, whose drop removes it.
func (d *DataPlane) push(ctx context.Context, f FileFrame) {
	k := keyOf(f)
	defer func() {
		d.mu.Lock()
		delete(d.pushes, k)
		d.mu.Unlock()
	}()
	log := d.Log.With("thread", f.ThreadID, "file", f.Name, "to", f.To)
	host, _, err := net.SplitHostPort(f.ToAddr)
	if err != nil || !IsTailnetIP(host) {
		log.Warn("not pushing: the receiver's address is not on the tailnet", "addr", f.ToAddr)
		return
	}
	wait, firstMissing := pushRetryMin, time.Time{}
	var pushed os.FileInfo
	// done removes the copy this push read, not another one.
	done := func() {
		if pushed == nil {
			return
		}
		paths := []string{d.spoolPath(f)}
		if f.Result {
			paths = d.resultCopies(f)
		}
		for _, p := range paths {
			if cur, err := os.Stat(p); err == nil && os.SameFile(cur, pushed) {
				_ = os.Remove(p)
				return
			}
		}
	}
	for ctx.Err() == nil && time.Now().Before(f.ExpiresAt) {
		var status int
		var err error
		status, pushed, err = d.pushOnce(ctx, f)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// The send may still be renaming its copy into place.
			if firstMissing.IsZero() {
				firstMissing = time.Now()
			} else if time.Since(firstMissing) > missingGrace {
				log.Warn("the spool copy is gone; reporting the file missing")
				d.report(f, FileMissing)
				return
			}
		case status == http.StatusOK:
			log.Info("file pushed", "bytes", f.Size)
			done()
			return
		case status == http.StatusForbidden:
			log.Warn("the receiver refused this host: no deliver capability towards it in the tailnet policy")
			done()
			d.report(f, FileRefused)
			return
		case status == http.StatusUnprocessableEntity:
			done() // the receiver reports it
			return
		default:
			log.Debug("push not taken; retrying", "status", status, "error", err, "retry_in", wait)
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		wait = min(wait*2, pushRetryMax)
	}
	if ctx.Err() == nil {
		done()
	}
}

// pushOnce makes one PUT of f's spool copy; at most maxPushesOut at once.
// It returns the copy it read.
func (d *DataPlane) pushOnce(ctx context.Context, f FileFrame) (int, os.FileInfo, error) {
	select {
	case d.pushSlots <- struct{}{}:
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
	defer func() { <-d.pushSlots }()
	in, err := os.Open(d.spoolPath(f))
	if err != nil {
		return 0, nil, err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil || st.Size() != f.Size {
		return 0, nil, fmt.Errorf("spool copy is not %d bytes: %w", f.Size, fs.ErrNotExist)
	}
	u := "http://" + f.ToAddr + "/v1/files/" + url.PathEscape(f.ThreadID) + "/" + strconv.FormatInt(f.Seq, 10) + "/" + f.SHA256
	ctx, cancel := context.WithTimeout(ctx, stallTimeout+time.Duration(f.Size/minRate+1)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, in)
	if err != nil {
		return 0, st, err
	}
	req.ContentLength = f.Size
	if f.Size == 0 {
		req.Body = http.NoBody
	}
	resp, err := pushClient.Do(req)
	if err != nil {
		return 0, st, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	return resp.StatusCode, st, nil
}

var pushClient = &http.Client{Transport: &http.Transport{
	DialContext:       (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
	DisableKeepAlives: true,
}}

// Take moves thread's received files of message seq into
// runDir/sub/<name> and returns their paths. A file missing from the
// quarantine is an error, unless an earlier run of the turn (a park, then
// the resume) took it and it still has its bytes.
//
// The run can write to runDir, so every step there goes through os.Root:
// a symlink a run left in runDir cannot point a write outside it.
func (d *DataPlane) Take(thread string, seq int64, files []FileInfo, runDir, sub string) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if d == nil || d.Quarantine == "" {
		return nil, errors.New("this listener does not receive files")
	}
	root, err := os.OpenRoot(runDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := root.MkdirAll(sub, 0o700); err != nil {
		return nil, err
	}
	var out []string
	for _, f := range files {
		if !peerdata.ValidFileName(f.Name) || !peerdata.ValidSHA256(f.SHA256) {
			return nil, fmt.Errorf("file %q has an invalid name or hash", f.Name)
		}
		dst := filepath.Join(sub, f.Name)
		if err := takeFile(root, d.quarantinePath(fileKey{thread, seq, f.SHA256}), dst, f.SHA256); err != nil {
			return nil, fmt.Errorf("file %q: %w", f.Name, err)
		}
		out = append(out, filepath.Join(runDir, dst))
	}
	return out, nil
}

// takeFile copies src into root as dst, checking its hash, and removes src.
func takeFile(root *os.Root, src, dst, sha string) error {
	in, err := os.Open(src)
	if errors.Is(err, fs.ErrNotExist) {
		if got, herr := hashIn(root, dst); herr == nil && got == sha {
			return nil
		}
		return errors.New("not on this host")
	}
	if err != nil {
		return err
	}
	defer in.Close()
	_ = root.Remove(dst) // a link or an older copy; never followed
	out, err := root.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != sha {
		err = errors.New("the quarantined copy changed")
	}
	if err != nil {
		_ = root.Remove(dst)
		return err
	}
	return os.Remove(src)
}

// hashIn hashes a regular file in root. Non-blocking open: a FIFO a run
// left there must not stall the listener.
func hashIn(root *os.Root, name string) (string, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, peerdata.MaxFileSize+1)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// outDir is where a run of thread leaves its result files, relative to its
// directory: per thread, because hosts without --checkout share one
// directory.
func outDir(thread string) string {
	return filepath.Join(filesDirName, "out", runDirName(thread))
}

// clearOut empties thread's out folder in runDir, through os.Root.
func clearOut(runDir, thread string) error {
	root, err := os.OpenRoot(runDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.RemoveAll(outDir(thread))
}

// SpoolResults copies the files a run of thread left in its out folder into
// the spool and returns them for the result. It takes plain files only, in
// name order, while they fit the limits; skipped says, for the summary,
// which it left and why.
//
// The run controls its directory, so nothing there is followed: no part of
// the out folder's path may be a link, each file must be a plain file with
// one link (a hard link to a file elsewhere is not the run's own), and it is
// opened without following links and checked to be the entry listed.
func (d *DataPlane) SpoolResults(thread, runDir string) (files []peerdata.File, skipped []string) {
	root, err := os.OpenRoot(runDir)
	if err != nil {
		return nil, nil
	}
	defer root.Close()
	out, err := openOut(root, thread)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			skipped = append(skipped, outDir(thread)+" "+err.Error())
		}
		return nil, skipped
	}
	defer out.Close()
	dir, err := out.Open(".")
	if err != nil {
		return nil, nil
	}
	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil || len(entries) == 0 {
		return nil, nil
	}
	if d == nil || d.Spool == "" {
		return nil, []string{"this host's listener has no spool"}
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	held, _ := dirSize(d.Spool)
	var total int64
	for _, e := range entries {
		name := e.Name()
		skip := func(why string) {
			if len(skipped) < 20 {
				skipped = append(skipped, strconv.Quote(name)+" "+why)
			}
		}
		info, err := out.Lstat(name)
		switch {
		case err != nil || !info.Mode().IsRegular():
			skip("is not a plain file")
		case links(info) != 1:
			skip("is a hard link")
		case !peerdata.ValidFileName(name):
			skip("has a name peer cannot send")
		case len(files) == peerdata.MaxFiles:
			skip("is past the 16 files a result may carry")
		case info.Size() > peerdata.MaxFileSize:
			skip("is over 32 MiB")
		case total+info.Size() > peerdata.MaxFilesTotal:
			skip("would pass the 64 MiB a result may carry")
		case held+total+info.Size() > maxSpool:
			skip("would pass this host's 256 MiB spool")
		case slices.ContainsFunc(files, func(g peerdata.File) bool { return strings.EqualFold(g.Name, name) }):
			skip("repeats another file's name")
		default:
			if _, low := lowOnMemory(info.Size()); low {
				skip("would leave this host under 1 GiB of free memory")
				continue
			}
			f, copyPath, err := d.spoolResult(out, name, info, thread)
			switch {
			case err != nil:
				skip("could not be copied: " + err.Error())
			case slices.ContainsFunc(files, func(g peerdata.File) bool { return g.SHA256 == f.SHA256 }):
				skip("repeats another file's bytes")
				_ = os.Remove(copyPath)
			default:
				files = append(files, f)
				total += f.Size
			}
		}
	}
	return files, skipped
}

// openOut opens thread's out folder under root, refusing a link anywhere on
// its path, and checks the folder opened is the one checked.
func openOut(root *os.Root, thread string) (*os.Root, error) {
	var last os.FileInfo
	for _, p := range []string{filesDirName, filepath.Join(filesDirName, "out"), outDir(thread)} {
		info, err := root.Lstat(p)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, errors.New("is not a plain folder")
		}
		last = info
	}
	out, err := root.OpenRoot(outDir(thread))
	if err != nil {
		return nil, err
	}
	if got, err := out.Stat("."); err != nil || !os.SameFile(got, last) {
		out.Close()
		return nil, errors.New("changed while it was opened")
	}
	return out, nil
}

// links is a file's hard link count (1 where the system does not say).
func links(info os.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink)
	}
	return 1
}

// spoolResult copies name in out, the file listed as info, into thread's
// spool folder as r-<sha256>.
func (d *DataPlane) spoolResult(out *os.Root, name string, info os.FileInfo, thread string) (peerdata.File, string, error) {
	in, err := out.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return peerdata.File{}, "", err
	}
	defer in.Close()
	if st, err := in.Stat(); err != nil || !st.Mode().IsRegular() || !os.SameFile(st, info) {
		return peerdata.File{}, "", errors.New("changed while it was copied")
	}
	dir := filepath.Join(d.Spool, runDirName(thread))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return peerdata.File{}, "", err
	}
	tmp, err := os.CreateTemp(dir, ".copy-*")
	if err != nil {
		return peerdata.File{}, "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(in, peerdata.MaxFileSize+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return peerdata.File{}, "", err
	case n > peerdata.MaxFileSize:
		return peerdata.File{}, "", errors.New("over 32 MiB")
	}
	f := peerdata.File{Name: name, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}
	if err := os.Chmod(tmp.Name(), 0o400); err != nil {
		return peerdata.File{}, "", err
	}
	dst := filepath.Join(dir, resultSpoolName(f.SHA256))
	return f, dst, os.Rename(tmp.Name(), dst)
}

// removeTaken deletes thread's files from runDir, through os.Root as Take.
func removeTaken(runDir, thread string) error {
	root, err := os.OpenRoot(runDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer root.Close()
	in := filepath.Join(filesDirName, "in")
	err = root.RemoveAll(filepath.Join(in, runDirName(thread)))
	_ = root.Remove(in) // only when empty
	_ = root.Remove(filesDirName)
	return err
}

// forget deletes what this host received for an ended thread.
func (d *DataPlane) forget(thread string) {
	if d == nil || d.Quarantine == "" {
		return
	}
	_ = os.RemoveAll(filepath.Join(d.Quarantine, runDirName(thread)))
}

// janitor deletes what outlived its use: spool copies past the queue
// window (result copies past their hour), quarantined and result files past
// the thread's life, partial writes, empty folders, and announcements past
// their expiry. Each root has its own rules: a result's name is the
// sender's, so no name pattern applies there.
func (d *DataPlane) janitor(now time.Time) {
	// Through os.Root: runs on this host can write the results folder, and a
	// folder swapped for a link between the listing and the delete must not
	// lead the delete outside it.
	prune := func(dir string, maxAge time.Duration, short func(rel, name string) time.Duration) {
		if dir == "" {
			return
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return
		}
		defer root.Close()
		var dirs []string
		_ = fs.WalkDir(root.FS(), ".", func(rel string, e fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if e.IsDir() {
				if rel != "." {
					dirs = append(dirs, rel)
				}
				return nil
			}
			age := maxAge
			if a := short(filepath.FromSlash(rel), e.Name()); a > 0 {
				age = a
			}
			if info, err := root.Lstat(rel); err == nil && now.Sub(info.ModTime()) > age {
				_ = root.Remove(rel)
			}
			return nil
		})
		for _, rel := range slices.Backward(dirs) {
			if info, err := root.Lstat(rel); err == nil && info.IsDir() && now.Sub(info.ModTime()) > partMaxAge {
				_ = root.Remove(rel) // only when empty
			}
		}
	}
	received := func(rel, _ string) time.Duration {
		if strings.HasPrefix(rel, partDir+string(filepath.Separator)) {
			return partMaxAge
		}
		return 0
	}
	prune(d.Spool, spoolMaxAge, func(_, name string) time.Duration {
		switch {
		case strings.HasPrefix(name, ".copy-"):
			return partMaxAge
		case strings.HasPrefix(name, "r-"):
			return resultSpoolMaxAge
		}
		return 0
	})
	prune(d.Quarantine, quarantineMaxAge, received)
	prune(d.Results, quarantineMaxAge, received)
	d.mu.Lock()
	for k, f := range d.expected {
		if now.After(f.ExpiresAt) {
			delete(d.expected, k)
		}
	}
	d.mu.Unlock()
}

// dirSize is the total size of the regular files under root.
func dirSize(root string) (int64, error) {
	var n int64
	err := filepath.WalkDir(root, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if e.Type().IsRegular() {
			if info, err := e.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n, err
}

// memAvailable reads MemAvailable from /proc/meminfo (Linux only).
func memAvailable() (int64, bool) {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, "MemAvailable:"); ok {
			kb, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
			return kb << 10, err == nil
		}
	}
	return 0, false
}
