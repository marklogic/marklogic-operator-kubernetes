package haproxyreload

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

const reloaderLockFile = "hack/haproxy-reloader.lock"

// repoRoot returns the repository root. The tests in this file read repository files, so they
// are skipped when the test binary runs outside the source tree, as it does in the HAProxy
// image (make test-haproxy-integration). Inside a source tree a missing file is a failure.
func repoRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Skip("not running from the source tree")
	}
	return root
}

// reloaderSourcesHash hashes the files that make up the reloader binary and its protocol
// with the operator: the reloader command and this package, without tests.
func reloaderSourcesHash(t *testing.T, root string) string {
	t.Helper()
	var files []string
	for _, dir := range []string{"cmd/haproxy-reloader", "pkg/haproxyreload"} {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if !entry.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
				files = append(files, dir+"/"+name)
			}
		}
	}
	sort.Strings(files)
	sum := sha256.New()
	for _, file := range files {
		content, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}
		sum.Write([]byte(file + "\x00"))
		sum.Write(content)
		sum.Write([]byte("\x00"))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// reloaderLockEntries returns the "<tag> <hash>" lines of the lock file, oldest first.
func reloaderLockEntries(t *testing.T, root string) [][2]string {
	t.Helper()
	file, err := os.Open(filepath.Join(root, reloaderLockFile))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var entries [][2]string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("%s: expected \"<tag> <sha256>\", got %q", reloaderLockFile, line)
		}
		entries = append(entries, [2]string{fields[0], fields[1]})
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatalf("%s has no entries", reloaderLockFile)
	}
	return entries
}

func fileValue(t *testing.T, path, pattern string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(pattern).FindSubmatch(content)
	if match == nil {
		t.Fatalf("%s: %s not found", path, pattern)
	}
	return string(match[1])
}

// The Helm chart runs the reloader from a fixed image tag, not from the running operator's
// tag, so an operator upgrade does not restart the HAProxy pods. That is only safe when the
// tag changes in every release that changes the reloader. Changing the reloader sources
// without adding a new tag to the lock file fails here.
func TestReloaderSourcesChangeOnlyWithNewTag(t *testing.T) {
	root := repoRoot(t)
	entries := reloaderLockEntries(t, root)

	seen := map[string]bool{}
	for _, entry := range entries {
		if seen[entry[0]] {
			t.Fatalf("%s lists tag %s twice; a changed reloader needs a new tag", reloaderLockFile, entry[0])
		}
		seen[entry[0]] = true
	}

	last := entries[len(entries)-1]
	if got := reloaderSourcesHash(t, root); got != last[1] {
		t.Fatalf("the reloader sources (cmd/haproxy-reloader, pkg/haproxyreload) changed since tag %s.\n"+
			"If tag %s is already published, release the change under a new tag:\n"+
			"  1. set HAPROXY_RELOADER_TAG in the Makefile and haproxyReloaderTag in charts/marklogic-operator-kubernetes/values.yaml,\n"+
			"  2. append this line to %s:\n     <new tag> %s\n"+
			"Then HAProxy pods restart once on upgrade, so say so in the release notes.\n"+
			"If tag %s is not published yet, replace the hash on its line in %s with %s; no new tag is needed.",
			last[0], last[0], reloaderLockFile, got, last[0], reloaderLockFile, got)
	}

	if tag := fileValue(t, filepath.Join(root, "Makefile"), `(?m)^HAPROXY_RELOADER_TAG \?= (\S+)`); tag != last[0] {
		t.Fatalf("Makefile HAPROXY_RELOADER_TAG is %s but %s ends with %s", tag, reloaderLockFile, last[0])
	}
	values := filepath.Join(root, "charts", "marklogic-operator-kubernetes", "values.yaml")
	if tag := fileValue(t, values, `(?m)^    haproxyReloaderTag: "?([^"\s]+)"?`); tag != last[0] {
		t.Fatalf("chart haproxyReloaderTag is %s but %s ends with %s", tag, reloaderLockFile, last[0])
	}
}

// An operator upgrade must not change the reloader image the chart gives HAProxy pods; a
// mirrored operator repository must be followed.
func TestChartKeepsReloaderImageAcrossOperatorUpgrade(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not installed")
	}
	chart := filepath.Join(repoRoot(t), "charts", "marklogic-operator-kubernetes")
	render := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("helm", append([]string{"template", "r", chart}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("helm template: %v\n%s", err, out)
		}
		match := regexp.MustCompile(`(?m)- name: HAPROXY_RELOADER_IMAGE\n\s+value: "([^"]+)"`).FindSubmatch(out)
		if match == nil {
			t.Fatalf("HAPROXY_RELOADER_IMAGE not found in the rendered chart:\n%s", out)
		}
		return string(match[1])
	}
	const operatorTag = "controllerManager.manager.image.tag="
	const operatorRepo = "controllerManager.manager.image.repository="

	before, after := render("--set", operatorTag+"1.4.0"), render("--set", operatorTag+"1.4.1")
	if before != after {
		t.Fatalf("upgrading the operator tag changed the reloader image: %s -> %s", before, after)
	}
	mirrored := render("--set", operatorRepo+"registry.example:5000/mirror/operator")
	if want := "registry.example:5000/mirror/operator:" + strings.SplitN(before, ":", 2)[1]; mirrored != want {
		t.Fatalf("a mirrored operator repository was not followed: got %s, want %s", mirrored, want)
	}
	if override := render("--set", "controllerManager.manager.haproxyReloaderImage=x/y:z"); override != "x/y:z" {
		t.Fatalf("haproxyReloaderImage did not override: %s", override)
	}
}
