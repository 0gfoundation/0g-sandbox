package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
)

func silentTappSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "tp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "t.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	conns := []net.Conn{}
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	return sock
}

func TestQ3SilentTappDoesNotHangStartup(t *testing.T) {
	sock := silentTappSocket(t)
	getenv := withEnv(t, prodEnv(sock, filepath.Join(t.TempDir(), "db.sqlite"), accountFakeFile(t)))
	old := startupCallTimeout
	startupCallTimeout = 300 * time.Millisecond
	t.Cleanup(func() { startupCallTimeout = old })
	done := make(chan error, 1)
	go func() {
		_, err := startupBroker(context.Background(), zap.NewNop(), getenv)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("startup succeeded against a silent tapp")
		}
		if !contains(err.Error(), "asking tapp for the app key") {
			t.Fatalf("error %q does not name the tapp call", err.Error())
		}
	case <-time.After(4 * time.Second):
		t.Fatal("startup hangs when tapp accepts and stays silent")
	}
}
