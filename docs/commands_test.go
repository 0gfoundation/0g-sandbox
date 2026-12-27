// Package docs holds the documents to what the command line tools take.
package docs

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	quoted  = regexp.MustCompile(`"(?:\\.|[^"\\])*"|'[^']*'`)
	command = regexp.MustCompile(`(?:(go run \./)?cmd/(user|provider)/?|\$(USER|PROVIDER)_CLI|\b0g-(user|provider)) ([a-z][a-z-]*)([^|;&#)` + "`" + `]*)`)
	glued   = regexp.MustCompile(`\$(?:USER|PROVIDER)_CLI\w+`)
	flags   = regexp.MustCompile(`(?:^|[\s\[])--?([a-z][a-z-]*)`)
	helped  = regexp.MustCompile(`(?m)^  -([a-z-]+)`)
)

func TestTheDocumentsNameCommandsThatExist(t *testing.T) {
	bin := t.TempDir()
	if out, err := exec.Command("go", "build", "-o", bin, "../cmd/user", "../cmd/provider").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	asked := map[string]map[string]bool{}
	takes := func(tool, name string) map[string]bool {
		key := tool + " " + name
		if known, ok := asked[key]; ok {
			return known
		}
		out, _ := exec.Command(filepath.Join(bin, tool), name, "-h").CombinedOutput()
		if bytes.Contains(out, []byte("unknown")) {
			asked[key] = nil
			return nil
		}
		asked[key] = map[string]bool{"h": true}
		for _, m := range helped.FindAllSubmatch(out, -1) {
			asked[key][string(m[1])] = true
		}
		return asked[key]
	}
	var files []string
	for _, pattern := range []string{"*.md", "../*.md", "../contracts/*.md", "../.claude/skills/*/SKILL.md", "../skills/*/SKILL.md"} {
		found, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, found...)
	}
	checked := 0
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(strings.ReplaceAll(string(text), "\\\n", " "), "\n") {
			for _, name := range glued.FindAllString(line, -1) {
				t.Errorf("%s: a blank is missing in %s", file, name)
			}
			for _, m := range command.FindAllStringSubmatch(quoted.ReplaceAllString(line, "x"), -1) {
				tool, name := strings.ToLower(m[2]+m[3]+m[4]), m[5]
				known := takes(tool, name)
				if known == nil {
					if m[1]+m[3] != "" {
						t.Errorf("%s: %s has no command %s", file, tool, name)
					}
					continue
				}
				checked++
				for _, f := range flags.FindAllStringSubmatch(m[6], -1) {
					if !known[f[1]] {
						t.Errorf("%s: %s %s has no --%s", file, tool, name, f[1])
					}
				}
			}
		}
	}
	if checked < 100 {
		t.Errorf("only %d commands found in %d documents", checked, len(files))
	}
	t.Logf("%d commands in %d documents", checked, len(files))
}

// Whoever installs the plugin gets skills/, whoever clones the repository
// .claude/skills.
func TestBothCopiesOfTheSkillsAreTheSame(t *testing.T) {
	ours, err := filepath.Glob("../.claude/skills/*/SKILL.md")
	if err != nil || len(ours) != 2 {
		t.Fatalf("%d skills, %v", len(ours), err)
	}
	for _, file := range ours {
		one, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		other, err := os.ReadFile(strings.Replace(file, ".claude/", "", 1))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(one, other) {
			t.Errorf("%s and its copy in skills/ differ", file)
		}
	}
}
