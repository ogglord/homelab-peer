package peerdata

import (
	"errors"
	"strings"
	"testing"
)

func TestValidFileName(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		"notes.txt": true, "räksmörgås.md": true, ".env": true, strings.Repeat("a", 128): true,
		"": false, ".": false, "..": false, "a/b": false, `a\b`: false, "a\nb": false, "a\x7fb": false,
		"a\u0085b": false, "a\u202eb": false, "a\u2028b": false, "a`b": true, strings.Repeat("a", 129): false, "\xff": false,
	} {
		if got := ValidFileName(name); got != want {
			t.Errorf("ValidFileName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestCheckFiles(t *testing.T) {
	t.Parallel()
	h := func(c string) string { return strings.Repeat(c, 64) }
	ok := []File{{Name: "a", Size: 1, SHA256: h("a")}, {Name: "b", Size: 0, SHA256: h("b")}}
	if err := CheckFiles(ok); err != nil {
		t.Fatalf("valid files: %v", err)
	}
	for name, files := range map[string][]File{
		"upper-case hash": {{Name: "a", Size: 1, SHA256: h("A")}},
		"short hash":      {{Name: "a", Size: 1, SHA256: "abc"}},
		"too big":         {{Name: "a", Size: MaxFileSize + 1, SHA256: h("a")}},
		"negative":        {{Name: "a", Size: -1, SHA256: h("a")}},
		"same name":       {{Name: "a", Size: 1, SHA256: h("a")}, {Name: "a", Size: 1, SHA256: h("b")}},
		"same hash":       {{Name: "a", Size: 1, SHA256: h("a")}, {Name: "b", Size: 1, SHA256: h("a")}},
		"total":           {{Name: "a", Size: MaxFileSize, SHA256: h("a")}, {Name: "b", Size: MaxFileSize, SHA256: h("b")}, {Name: "c", Size: 1, SHA256: h("c")}},
		"bad name":        {{Name: "../x", Size: 1, SHA256: h("a")}},
		"same name, case": {{Name: "A.txt", Size: 1, SHA256: h("a")}, {Name: "a.txt", Size: 1, SHA256: h("b")}},
	} {
		if CheckFiles(files) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	many := make([]File, MaxFiles+1)
	for i := range many {
		many[i] = File{Name: string(rune('a' + i)), Size: 1, SHA256: h(string("0123456789abcdef"[i%16]))}
	}
	if CheckFiles(many) == nil {
		t.Error("17 files accepted")
	}
}

func TestResolve(t *testing.T) {
	t.Parallel()
	p, err := Resolve("homelab", []CapEntry{{Role: RoleTrusted}, {Role: RoleTrusted}})
	if err != nil || p.Host != "homelab" || p.Role != RoleTrusted {
		t.Fatalf("role = %+v %v", p, err)
	}
	for name, entries := range map[string][]CapEntry{
		"none":      nil,
		"no role":   {{}},
		"unknown":   {{Role: "admin"}},
		"two roles": {{Role: RoleTrusted}, {Role: RoleLimited}},
	} {
		if _, err := Resolve("x", entries); !errors.Is(err, ErrNoCapability) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := Resolve("", []CapEntry{{Role: RoleTrusted}}); err == nil {
		t.Error("no machine name accepted")
	}
	if HostName("", "devbox.tail1.ts.net.") != "devbox" || HostName("mac", "x.ts.net.") != "mac" {
		t.Error("HostName")
	}
}
