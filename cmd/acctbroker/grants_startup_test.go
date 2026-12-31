package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestG2GranteeAppsParse(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
	}{
		{"", nil},
		{"attestor", []string{"attestor"}},
		{" attestor , other ", []string{"attestor", "other"}},
	}
	for _, tc := range cases {
		got, err := parseGranteeApps(tc.raw)
		if err != nil {
			t.Fatalf("%q: %v", tc.raw, err)
		}
		if len(got) != len(tc.want) {
			t.Fatalf("%q parsed to %v", tc.raw, got)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("%q parsed to %v", tc.raw, got)
			}
		}
	}
	if _, err := parseGranteeApps("attestor,,other"); err == nil || !strings.Contains(err.Error(), "GRANTEE_APPS") {
		t.Fatalf("an empty name must stop the start: %v", err)
	}
	if _, err := parseGranteeApps("attestor, attestor"); err == nil || !strings.Contains(err.Error(), "GRANTEE_APPS") {
		t.Fatalf("the same name twice must stop the start: %v", err)
	}
}

func TestG2StartupNamesGranteeAppsAndRefusesBrokenOnes(t *testing.T) {
	_, sock := startFakeTapp(t)
	base := func(extra map[string]string) map[string]string {
		env := prodEnv(sock, filepath.Join(t.TempDir(), "db.sqlite"), accountFakeFile(t))
		for k, v := range extra {
			env[k] = v
		}
		return env
	}
	core, _ := observer.New(zap.InfoLevel)
	env := base(map[string]string{"GRANTEE_APPS": " attestor , attestor-2 ", "APPROVED_CODE_FILE": approvedCodeFile(t)})
	getenv := withEnv(t, env)
	app, err := startupBroker(context.Background(), zap.New(core), getenv)
	if err != nil {
		t.Fatalf("startup with grantee apps: %v", err)
	}
	t.Cleanup(func() { app.CloseStores() })
	got := app.broker.GranteeApps()
	if len(got) != 2 || got[0] != "attestor" || got[1] != "attestor-2" {
		t.Fatalf("grantee apps = %v", got)
	}
	for _, raw := range []string{"attestor,,attestor-2", "attestor, attestor"} {
		env := base(map[string]string{"GRANTEE_APPS": raw, "APPROVED_CODE_FILE": approvedCodeFile(t)})
		getenv := withEnv(t, env)
		core, _ := observer.New(zap.InfoLevel)
		_, err := startupBroker(context.Background(), zap.New(core), getenv)
		if err == nil || !strings.Contains(err.Error(), "GRANTEE_APPS") {
			t.Fatalf("startup with %q: err %v", raw, err)
		}
	}
}
