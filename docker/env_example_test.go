// Package docker holds the files a provider and a broker are deployed with. Only the checks on them are Go.
package docker

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

var (
	remarkForValue = regexp.MustCompile(`(?m)^[A-Z][A-Z0-9_]*=[ \t]+#.*$`)
	namedSetting   = regexp.MustCompile(`(?m)^(?:# ?)?([A-Z][A-Z0-9_]*)=`)
	takenFromEnv   = regexp.MustCompile(`\$\{([A-Z][A-Z0-9_]*)`)
)

// Behind an empty setting Docker Compose takes a remark for the value.
func TestAnEmptySettingHasNoRemarkBehindIt(t *testing.T) {
	files, err := filepath.Glob("*/.env.example")
	if err != nil || len(files) != 2 {
		t.Fatalf("example files: %v, %v", files, err)
	}
	for _, file := range files {
		for _, line := range remarkForValue.FindAllString(read(t, file), -1) {
			t.Errorf("%s: %s", file, line)
		}
	}
}

func TestTheExampleNamesWhatTheProvidersFileTakes(t *testing.T) {
	named := map[string]bool{}
	for _, m := range namedSetting.FindAllStringSubmatch(read(t, "sandbox/.env.example"), -1) {
		named[m[1]] = true
	}
	taken := takenFromEnv.FindAllStringSubmatch(read(t, "sandbox/docker-compose.yml"), -1)
	if len(taken) < 40 {
		t.Fatalf("only %d settings found in the deployment file", len(taken))
	}
	for _, m := range taken {
		if !named[m[1]] {
			t.Errorf("sandbox/.env.example does not name %s", m[1])
			named[m[1]] = true
		}
	}
}

func read(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
