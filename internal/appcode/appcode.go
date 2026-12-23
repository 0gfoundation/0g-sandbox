// Package appcode tells which released version of a tapp application a machine
// runs: it compares the starts that the machine's TEE has measured with a list
// of approved releases. The hashes in TappRegistry are not enough for that,
// because the application's owner writes them.
package appcode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
)

// Release is one approved version. Every measured file has to be named: in
// Files with its hash, or in FreeFiles when each operator has its own.
type Release struct {
	Name        string            `json:"name"`
	Retired     bool              `json:"retired,omitempty"`
	ComposeHash string            `json:"compose_hash"`
	Images      map[string]string `json:"images"`
	Files       map[string]string `json:"files"`
	FreeFiles   []string          `json:"free_files"`
}

type List struct {
	Releases []Release `json:"releases"`
}

var (
	fileHash  = regexp.MustCompile(`^[0-9a-f]{96}$`)
	imageHash = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func LoadList(path string) (*List, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("approved code: %w", err)
	}
	return ParseList(raw)
}

func ParseList(raw []byte) (*List, error) {
	var l List
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return nil, fmt.Errorf("approved code: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("approved code: text after the list")
	}
	if l.Releases == nil {
		return nil, errors.New(`approved code: "releases" is missing`)
	}
	for i, r := range l.Releases {
		if err := r.check(); err != nil {
			return nil, fmt.Errorf("approved code: release %d (%q): %w", i+1, r.Name, err)
		}
	}
	return &l, nil
}

func (r Release) check() error {
	if r.Name == "" || len(r.Name) > 100 {
		return errors.New("a name of 1 to 100 characters is needed")
	}
	if !fileHash.MatchString(r.ComposeHash) {
		return errors.New("compose_hash must be 96 lowercase hex characters")
	}
	if len(r.Images) == 0 {
		return errors.New("images is empty")
	}
	for service, digest := range r.Images {
		if service == "" || !imageHash.MatchString(digest) {
			return fmt.Errorf("image of %q must be sha256: and 64 lowercase hex characters", service)
		}
	}
	for name, hash := range r.Files {
		if name == "" || !fileHash.MatchString(hash) {
			return fmt.Errorf("hash of file %q must be 96 lowercase hex characters", name)
		}
		if slices.Contains(r.FreeFiles, name) {
			return fmt.Errorf("file %q is both fixed and free", name)
		}
	}
	return nil
}

// Start is one measured start of the application on one machine. Proven is false
// when the scan could not tie the recorded text to the measured log.
type Start struct {
	At          int64             `json:"at"`
	Result      string            `json:"result"`
	Proven      bool              `json:"proven"`
	ComposeHash string            `json:"compose_hash"`
	Images      map[string]string `json:"images"`
	Files       map[string]string `json:"files"`
}

func (s Start) sameCode(o Start) bool {
	return s.ComposeHash == o.ComposeHash && maps.Equal(s.Images, o.Images) && maps.Equal(s.Files, o.Files)
}

func (r Release) matches(s Start) bool {
	if s.ComposeHash != r.ComposeHash || !maps.Equal(s.Images, r.Images) {
		return false
	}
	for name, hash := range s.Files {
		if want, fixed := r.Files[name]; fixed {
			if hash != want {
				return false
			}
		} else if !slices.Contains(r.FreeFiles, name) {
			return false
		}
	}
	for name := range r.Files {
		if _, measured := s.Files[name]; !measured {
			return false
		}
	}
	return true
}

// Covers says that o approves nothing that r does not approve already, now or as retired.
func (r Release) Covers(o Release) bool {
	return r.ComposeHash == o.ComposeHash && maps.Equal(r.Images, o.Images) && maps.Equal(r.Files, o.Files) &&
		slices.Equal(slices.Sorted(slices.Values(r.FreeFiles)), slices.Sorted(slices.Values(o.FreeFiles))) && (!r.Retired || o.Retired)
}

// Node is what one machine has started since it booted: this application's
// starts, each distinct code once, and the names of the other applications.
type Node struct {
	Signer string   `json:"node"`
	Starts []Start  `json:"starts"`
	Others []string `json:"other_apps"`
}

type Running struct {
	Nodes []Node `json:"nodes"`
}

// add keeps the newest start of each code and result, so what is stored does
// not grow with the number of restarts.
func (n *Node) add(s Start) {
	for i, have := range n.Starts {
		if have.Result == s.Result && have.Proven == s.Proven && have.sameCode(s) {
			n.Starts[i].At = max(have.At, s.At)
			return
		}
	}
	n.Starts = append(n.Starts, s)
}

func (r Running) OtherApps() []string {
	others := []string{}
	for _, n := range r.Nodes {
		others = append(others, n.Others...)
	}
	slices.Sort(others)
	return slices.Compact(others)
}

const succeeded = "success"

// Seen is the newest start of one node, with the release it belongs to.
type Seen struct {
	Node    string `json:"node"`
	Release string `json:"release"`
	Start
}

type Verdict struct {
	Approved bool
	Name     string // of the running release, or of the two during an upgrade
	Why      string // when it is not approved
	Newest   []Seen
}

// Judge approves an application when each of its machines has only ever started
// known releases of it since it booted, and runs one that is not retired. An
// earlier start counts too: unknown code may have changed what runs today.
func (l *List) Judge(r Running) Verdict {
	v := Verdict{Approved: len(r.Nodes) > 0}
	if !v.Approved {
		v.Why = "no machine"
	}
	refuse := func(node, why string) {
		if v.Approved {
			v.Approved, v.Why = false, node+": "+why
		}
	}
	names := []string{}
	for _, n := range r.Nodes {
		if len(n.Starts) == 0 {
			refuse(n.Signer, "no measured start")
			continue
		}
		newest := slices.MaxFunc(n.Starts, func(a, b Start) int { return int(a.At - b.At) }).At
		for _, s := range n.Starts {
			release := l.releaseOf(s)
			name := ""
			if release != nil {
				name = release.Name
			}
			if s.At == newest {
				v.Newest = append(v.Newest, Seen{Node: n.Signer, Release: name, Start: s})
			}
			switch {
			case !s.Proven:
				refuse(n.Signer, "a start that the scan could not prove")
			case release == nil:
				refuse(n.Signer, "a start of code that is not approved")
			case s.At != newest:
			case s.Result != succeeded:
				refuse(n.Signer, "the last start failed")
			case release.Retired:
				refuse(n.Signer, "runs "+name+", which is retired")
			case !slices.Contains(names, name):
				names = append(names, name)
			}
		}
	}
	if v.Approved {
		v.Name = strings.Join(names, ", ")
	}
	return v
}

// releaseOf prefers a release that is not retired: a name may be listed twice
// while an old entry is being taken out.
func (l *List) releaseOf(s Start) *Release {
	var retired *Release
	for i := range l.Releases {
		r := &l.Releases[i]
		if !r.matches(s) {
			continue
		}
		if !r.Retired {
			return r
		}
		retired = r
	}
	return retired
}
