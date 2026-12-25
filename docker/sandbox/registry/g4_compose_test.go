package registry

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type composeService struct {
	Entrypoint  []string `yaml:"entrypoint"`
	Environment any      `yaml:"environment"`
	Volumes     []string `yaml:"volumes"`
}

type composeFile struct {
	Services map[string]composeService `yaml:"services"`
}

func TestG4ComposeRunsServeScript(t *testing.T) {
	t.Parallel()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		compose   string
		mountProd string
	}{
		{compose: filepath.Join(wd, "..", "..", "..", "docker-compose.yml"), mountProd: "./docker/sandbox/registry/serve.sh:/serve.sh:ro"},
		{compose: filepath.Join(wd, "..", "docker-compose.yml"), mountProd: "./registry/serve.sh:/serve.sh:ro"},
	} {
		raw, err := os.ReadFile(c.compose)
		if err != nil {
			t.Fatalf("%s: %v", c.compose, err)
		}
		var f composeFile
		if err := yaml.Unmarshal(raw, &f); err != nil {
			t.Fatalf("%s: %v", c.compose, err)
		}
		svc, ok := f.Services["registry"]
		if !ok {
			t.Fatalf("%s has no registry service", c.compose)
		}
		if len(svc.Entrypoint) != 2 || svc.Entrypoint[0] != "/bin/sh" || svc.Entrypoint[1] != "/serve.sh" {
			t.Fatalf("%s: registry entrypoint is %v, want [/bin/sh /serve.sh]", c.compose, svc.Entrypoint)
		}
		found := false
		for _, v := range svc.Volumes {
			if v == c.mountProd {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s: registry does not mount %s, has %v", c.compose, c.mountProd, svc.Volumes)
		}
		env, ok := svc.Environment.(map[string]any)
		if !ok {
			t.Fatalf("%s: registry environment is %T, want a map", c.compose, svc.Environment)
		}
		for name, want := range map[string]string{
			"REGISTRY_CLEANUP_HOURS": "${REGISTRY_CLEANUP_HOURS:-24}",
			"REGISTRY_KEEP_BACKUPS":  "${REGISTRY_KEEP_BACKUPS:-2}",
		} {
			if got := fmt.Sprint(env[name]); got != want {
				t.Fatalf("%s: registry %s is %q, want %q", c.compose, name, got, want)
			}
		}
	}
}

func TestG4EnvExampleListsBothSettings(t *testing.T) {
	t.Parallel()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(wd, "..", ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"REGISTRY_CLEANUP_HOURS=24",
		"REGISTRY_KEEP_BACKUPS=2",
	} {
		n := 0
		for _, l := range strings.Split(string(raw), "\n") {
			if strings.TrimSpace(l) == line {
				n++
			}
		}
		if n != 1 {
			t.Fatalf(".env.example has %d lines %q, want exactly 1", n, line)
		}
	}
}
