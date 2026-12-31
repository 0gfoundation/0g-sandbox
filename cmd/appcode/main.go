// Command appcode prints, for one application, an entry of the approved-code
// list for every version its machines have started since they booted, as the
// scan has measured them. Read what it prints before you approve it: it shows
// what runs, not what should run.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appcode"
)

func main() {
	scan := flag.String("scan", "", "address of the scan, https://…")
	pin := flag.String("pin", "", "sha256 of the scan's TLS public key; empty: any certificate the system trusts")
	app := flag.String("app", "", "tapp app id")
	free := flag.String("free", ".env,fullchain.pem,wildcard.pem", "files of which each operator has its own")
	flag.Parse()
	if *scan == "" || *app == "" {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(os.Stdout, *scan, *pin, *app, strings.Split(*free, ",")); err != nil {
		fmt.Fprintln(os.Stderr, "appcode:", err)
		os.Exit(1)
	}
}

func run(out io.Writer, scanURL, pin, app string, free []string) error {
	s := &appcode.Scan{PerCall: 30 * time.Second}
	if pin == "" {
		pin = "system"
		s.Client = func(string) (*http.Client, error) { return &http.Client{}, nil }
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	nodes, err := s.CurrentNodes(ctx, scanURL, pin, app)
	if err != nil {
		return err
	}
	running, err := s.Running(ctx, scanURL, pin, app, nodes)
	if err != nil {
		return err
	}
	list := appcode.List{Releases: []appcode.Release{}}
	for _, n := range running.Nodes {
		newest := int64(0)
		for _, st := range n.Starts {
			newest = max(newest, st.At)
		}
		for _, st := range n.Starts {
			if !st.Proven {
				return fmt.Errorf("%s has a start that the scan could not prove", n.Signer)
			}
			r := appcode.Release{Name: app + " " + time.Unix(st.At, 0).UTC().Format("2006-01-02 15:04"), Retired: st.At != newest,
				ComposeHash: st.ComposeHash, Images: st.Images, Files: map[string]string{}, FreeFiles: []string{}}
			for name, hash := range st.Files {
				if slices.Contains(free, name) {
					r.FreeFiles = append(r.FreeFiles, name)
				} else {
					r.Files[name] = hash
				}
			}
			slices.Sort(r.FreeFiles)
			if !slices.ContainsFunc(list.Releases, func(have appcode.Release) bool { return have.Covers(r) }) {
				list.Releases = append(list.Releases, r)
			}
		}
		if len(n.Others) > 0 {
			fmt.Fprintf(os.Stderr, "%s has also started: %s\n", n.Signer, strings.Join(n.Others, ", "))
		}
	}
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if _, err := appcode.ParseList(raw); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(raw))
	return err
}
