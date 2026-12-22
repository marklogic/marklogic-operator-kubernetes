package k8sutil

import (
	"archive/zip"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestClusterJoinScript(t *testing.T) {
	for _, tool := range []string{"bash", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("script integration test requires %s", tool)
		}
	}
	helper, err := filepath.Abs("scripts/cluster-join.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, state        string
		fail, tls          bool
		installs, restarts int
		downloads          int // expected bootstrap cluster-config requests; -1 skips the check
	}{
		{"partial-join", "standalone", false, false, 1, 1, -1},
		{"joined", "joined", false, false, 0, 0, -1},
		{"bootstrap-unavailable", "joined", true, false, 0, 0, -1},
		{"download-fails", "standalone", true, false, 0, 0, 2},
		{"unauthorized", "standalone", true, false, 0, 0, 1},
		{"forbidden", "standalone", true, false, 0, 0, 1},
		{"transport-fails", "standalone", true, false, 0, 0, -1},
		{"invalid-zip", "standalone", true, false, 0, 0, -1},
		{"install-fails", "standalone", true, false, 2, 0, -1},
		{"install-not-committed", "standalone", true, false, 1, 1, -1},
		{"different-cluster", "foreign", true, false, 0, 0, -1},
		{"invalid-local-xml", "invalid", true, false, 0, 0, -1},
		{"truncated-local-xml", "truncated", true, false, 0, 0, -1},
		{"group-creation-race", "standalone", false, false, 1, 1, -1},
		{"tls-partial-join", "standalone", false, true, 1, 1, -1},
		{"tls-joined", "joined", false, true, 0, 0, -1},
		{"truncated-zip", "standalone", true, false, 0, 0, -1},
		{"corrupt-zip", "standalone", true, false, 0, 0, -1},
		{"incomplete-host-record", "incomplete", true, false, 0, 0, -1},
		{"mismatched-inner-tag", "mismatched", true, false, 0, 0, 0},
		{"doctype-local-xml", "doctype", true, false, 0, 0, 0},
		// Images ship python3 or xmllint and may lack unzip; MarkLogic 12.x ubi9-rootless has
		// xmllint, od and tail only.
		{"partial-join-python3", "standalone", false, false, 1, 1, -1},
		{"truncated-zip-python3", "standalone", true, false, 0, 0, -1},
		{"corrupt-zip-python3", "standalone", true, false, 0, 0, -1},
		{"partial-join-xmllint", "standalone", false, false, 1, 1, -1},
		{"joined-xmllint", "joined", false, false, 0, 0, -1},
		{"different-cluster-xmllint", "foreign", true, false, 0, 0, -1},
		{"invalid-local-xml-xmllint", "invalid", true, false, 0, 0, -1},
		{"truncated-local-xml-xmllint", "truncated", true, false, 0, 0, -1},
		{"incomplete-host-record-xmllint", "incomplete", true, false, 0, 0, -1},
		{"mismatched-inner-tag-xmllint", "mismatched", true, false, 0, 0, 0},
		{"doctype-local-xml-xmllint", "doctype", true, false, 0, 0, 0},
		{"invalid-zip-xmllint", "standalone", true, false, 0, 0, -1},
		{"truncated-zip-xmllint", "standalone", true, false, 0, 0, -1},
		// Without python3 or xmllint hosts.xml cannot be parsed, so the join stops before any download.
		{"xml-parser-unavailable", "standalone", true, false, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			scenario := strings.TrimSuffix(strings.TrimSuffix(tc.name, "-python3"), "-xmllint")
			var zipTools []string // nil keeps the host PATH
			switch {
			case strings.HasSuffix(tc.name, "-python3"):
				zipTools = []string{"python3"}
			case strings.HasSuffix(tc.name, "-xmllint"):
				zipTools = []string{"xmllint", "od", "tail"}
			case tc.name == "xml-parser-unavailable":
				scenario = "partial-join"
				zipTools = []string{}
			}
			zipFile, err := os.Create(filepath.Join(dir, "cluster.zip"))
			if err != nil {
				t.Fatal(err)
			}
			zipWriter := zip.NewWriter(zipFile)
			zipEntry, err := zipWriter.Create("configuration.xml")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := zipEntry.Write([]byte("<configuration/>")); err != nil {
				t.Fatal(err)
			}
			if err := zipWriter.Close(); err != nil {
				t.Fatal(err)
			}
			if err := zipFile.Close(); err != nil {
				t.Fatal(err)
			}
			if scenario == "corrupt-zip" {
				archive, err := os.ReadFile(filepath.Join(dir, "cluster.zip"))
				if err != nil {
					t.Fatal(err)
				}
				archive[30+len("configuration.xml")] ^= 0xff
				if err := os.WriteFile(filepath.Join(dir, "cluster.zip"), archive, 0600); err != nil {
					t.Fatal(err)
				}
			}
			self := realHostRecord("200", "joiner.example")
			bootstrap := realHostRecord("100", "bootstrap.example")
			body := self
			if tc.state == "joined" {
				body += bootstrap
			}
			if tc.state == "foreign" {
				body += realHostRecord("300", "other.example")
			}
			xml := realHostsDocument(body)
			if err := os.WriteFile(filepath.Join(dir, "hosts-joined.xml"),
				[]byte(realHostsDocument(self+bootstrap)), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.state == "invalid" {
				xml = "not XML"
			}
			if tc.state == "truncated" {
				xml = `<hosts xmlns="http://marklogic.com/xdmp/hosts">` + self +
					`<host><host-id>100`
			}
			if tc.state == "incomplete" {
				xml = `<hosts xmlns="http://marklogic.com/xdmp/hosts">` + self +
					`<host><host-id>100</host-id></host></hosts>`
			}
			if tc.state == "mismatched" {
				xml = realHostsDocument(strings.Replace(self,
					"<host-mode>normal</host-mode>", "<host-mode>normal</wrong-tag>", 1))
			}
			if tc.state == "doctype" {
				xml = strings.Replace(realHostsDocument(self), "\n<hosts",
					"\n<!DOCTYPE hosts [<!ENTITY x \"y\">]>\n<hosts", 1)
			}
			if err := os.WriteFile(filepath.Join(dir, "hosts.xml"), []byte(xml), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "-c", joinScriptHarness)
			cmd.Env = append(os.Environ(), "HELPER="+helper, "CASE="+scenario, "TEST_DIR="+dir,
				"ZIP_FIXTURE="+filepath.Join(dir, "cluster.zip"))
			if zipTools != nil {
				cmd.Env = append(cmd.Env, "PATH="+restrictedPath(t, zipTools...))
			}
			if tc.tls {
				cmd.Env = append(cmd.Env, "TEST_PROTOCOL=https", "TEST_HTTPS_OPTION=-k")
			}
			out, runErr := cmd.CombinedOutput()
			if (runErr != nil) != tc.fail {
				t.Fatalf("error=%v; want failure=%v\n%s", runErr, tc.fail, out)
			}
			trace, _ := os.ReadFile(filepath.Join(dir, "trace"))
			if n := strings.Count(string(trace), "INSTALL\n"); n != tc.installs {
				t.Fatalf("installs=%d want %d; %s", n, tc.installs, trace)
			}
			if n := strings.Count(string(trace), "RESTART\n"); n != tc.restarts {
				t.Fatalf("restarts=%d want %d; %s", n, tc.restarts, trace)
			}
			if tc.downloads >= 0 {
				if n := strings.Count(string(trace), "bootstrap.example:8001/admin/v1/cluster-config\n"); n != tc.downloads {
					t.Fatalf("bootstrap cluster-config requests=%d want %d; %s", n, tc.downloads, trace)
				}
			}
			if tc.tls && strings.Contains(string(trace), "http://bootstrap.example") {
				t.Fatalf("TLS join used plaintext to reach bootstrap: %s", trace)
			}
			if tc.fail && strings.Contains(string(out), "Cluster join completed") {
				t.Fatalf("failure reported success: %s", out)
			}
			if tc.name == "xml-parser-unavailable" && !strings.Contains(string(out), "no XML parser") {
				t.Fatalf("expected the missing XML parser to stop the join: %s", out)
			}
		})
	}
}

func TestClusterJoinZipValidWithoutValidator(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("script test requires bash")
	}
	helper, err := filepath.Abs("scripts/cluster-join.sh")
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "cluster.zip")
	if err := os.WriteFile(archive, []byte("PK\003\004"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", `source "$HELPER"; cluster_join_zip_valid "$ARCHIVE"; echo "rc=$?"`)
	cmd.Env = append(os.Environ(), "HELPER="+helper, "ARCHIVE="+archive, "PATH="+restrictedPath(t))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "rc=2" {
		t.Fatalf("cluster_join_zip_valid without unzip or python3 = %q, want rc=2", got)
	}
}

// TestClusterJoinHostsParsersAgree runs the python3 and xmllint hosts.xml parsers on the same
// documents; whichever one an image provides must accept and report exactly the same records.
func TestClusterJoinHostsParsersAgree(t *testing.T) {
	for _, tool := range []string{"bash", "python3", "xmllint", "iconv"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("parser parity test requires %s", tool)
		}
	}
	helper, err := filepath.Abs("scripts/cluster-join.sh")
	if err != nil {
		t.Fatal(err)
	}
	host := func(id, name string) string {
		return "<host><host-id>" + id + "</host-id><host-name>" + name + "</host-name></host>"
	}
	doc := func(body string) string {
		return `<hosts xmlns="http://marklogic.com/xdmp/hosts">` + body + `</hosts>`
	}
	utf16 := func(text string) string {
		cmd := exec.Command("iconv", "-f", "UTF-8", "-t", "UTF-16")
		cmd.Stdin = strings.NewReader(text)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	for _, tc := range []struct {
		name, xml, want string // want is the record output, or "" for rejection
	}{
		{"real-layout", realHostsDocument(realHostRecord("200", "joiner.example") + realHostRecord("100", "bootstrap.example")),
			"200\tjoiner.example\n100\tbootstrap.example"},
		{"prefixed-namespace", `<h:hosts xmlns:h="http://marklogic.com/xdmp/hosts"><h:host><h:host-id>1</h:host-id><h:host-name>a</h:host-name></h:host></h:hosts>`, "1\ta"},
		{"surrounding-whitespace", doc(host("\n 7\t", " a.example\r\n")), "7\ta.example"},
		{"cdata-and-comment", doc(host("1<!--c-->2", "<![CDATA[a.example]]>")), "12\ta.example"},
		{"doctype-text-in-comment", "<!-- literal <!DOCTYPE in comment -->" + doc(host("1", "a.example")), "1\ta.example"},
		{"dtd-like-line-in-comment", "<!-- x\n  DTD(fake) -->" + doc(host("1", "a.example")), "1\ta.example"},
		{"doctype-text-in-processing-instruction", "<?pi <!DOCTYPE x?>" + doc(host("1", "a.example")), "1\ta.example"},
		{"utf16-without-dtd", utf16(`<?xml version="1.0" encoding="UTF-16"?>` + doc(host("1", "a.example"))), "1\ta.example"},
		{"child-element-in-id", doc(host("1<x>2</x>", "a.example")), ""},
		{"child-element-in-name", doc(host("1", "a<x/>")), ""},
		{"utf16-empty-doctype", utf16(`<?xml version="1.0" encoding="UTF-16"?>` + "\n<!DOCTYPE hosts []>\n" + doc(host("1", "a.example"))), ""},
		{"internal-entity", "<!DOCTYPE hosts [<!ENTITY e \"1\">]>" + doc(host("&e;", "a.example")), ""},
		{"internal-space", doc(host("1 2", "a.example")), ""},
		{"non-breaking-space", doc(host("\u00a01", "a.example")), ""},
		{"duplicate-id", doc("<host><host-id>1</host-id><host-id>2</host-id><host-name>a</host-name></host>"), ""},
		{"missing-name", doc("<host><host-id>1</host-id></host>"), ""},
		{"non-numeric-id", doc(host("1a", "a.example")), ""},
		{"no-hosts", doc(""), ""},
		{"wrong-root", `<other>` + host("1", "a") + `</other>`, ""},
		{"not-xml", "not XML", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "hosts.xml")
			if err := os.WriteFile(file, []byte(tc.xml), 0600); err != nil {
				t.Fatal(err)
			}
			results := map[string]string{}
			for _, parser := range []string{"python", "xmllint"} {
				cmd := exec.Command("bash", "-c", `source "$HELPER"; cluster_join_hosts_records_`+parser+` "$FILE"; echo "rc=$?"`)
				cmd.Env = append(os.Environ(), "HELPER="+helper, "FILE="+file)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%s: %v: %s", parser, err, out)
				}
				results[parser] = strings.TrimSpace(string(out))
			}
			want := "rc=1"
			if tc.want != "" {
				want = tc.want + "\nrc=0"
			}
			for parser, got := range results {
				if got != want {
					t.Errorf("%s parser = %q, want %q", parser, got, want)
				}
			}
		})
	}
}

func TestClusterJoinZipStructuralCheck(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("script test requires bash")
	}
	helper, err := filepath.Abs("scripts/cluster-join.sh")
	if err != nil {
		t.Fatal(err)
	}
	archive := func(comment string, payload []byte) []byte {
		var buffer bytes.Buffer
		writer := zip.NewWriter(&buffer)
		for _, name := range []string{"a.xml", "b.xml"} {
			entry, err := writer.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := entry.Write(payload); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.SetComment(comment); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return buffer.Bytes()
	}
	valid := archive("", []byte("<configuration/>"))
	corruptOffset := bytes.Clone(valid)
	corruptOffset[len(corruptOffset)-6]++ // central directory offset, low byte
	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"valid", valid, "rc=0"},
		{"valid-with-comment", archive("PK\005\006 in a comment", []byte("<configuration/>")), "rc=0"},
		{"valid-larger-than-search-window", archive("", bytes.Repeat([]byte("x"), 70000)), "rc=0"},
		{"truncated-before-end-record", []byte("PK\003\004configuration"), "rc=1"},
		// Keeps the end-of-central-directory signature but drops the rest of the record.
		{"truncated-end-record", valid[:len(valid)-18], "rc=1"},
		{"trailing-garbage", append(bytes.Clone(valid), "<html/>"...), "rc=1"},
		{"wrong-central-directory-offset", corruptOffset, "rc=1"},
		{"html-error-page", []byte("<html>PK\005\006</html>"), "rc=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "cluster.zip")
			if err := os.WriteFile(file, tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "-c", `source "$HELPER"; cluster_join_zip_valid "$ARCHIVE"; echo "rc=$?"`)
			cmd.Env = append(os.Environ(), "HELPER="+helper, "ARCHIVE="+file, "PATH="+restrictedPath(t, "od", "tail"))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Fatalf("structural check = %q, want %s", got, tc.want)
			}
		})
	}
}

const joinScriptHarness = `
source "$HELPER"
N_RETRY=2
RETRY_INTERVAL=0
MARKLOGIC_DATA_DIR=$TEST_DIR
MARKLOGIC_BOOTSTRAP_HOST=bootstrap.example
MARKLOGIC_GROUP=dnode
MARKLOGIC_ADMIN_USERNAME=test
MARKLOGIC_ADMIN_PASSWORD=test
HTTP_PROTOCOL=${TEST_PROTOCOL:-http}
HTTPS_OPTION=${TEST_HTTPS_OPTION:-}
info() { echo "$*"; }
error() { echo "$*" >&2; }
restart_check() { echo RESTART >> "$TEST_DIR/trace"; }
curl() {
    local output url code=200 body='<ok/>'
    while (($#)); do
        case "$1" in
            -o) output=$2; shift 2 ;;
            --connect-timeout|--max-time|-w|--user|-H|-X|--data-urlencode|--data-binary) shift 2 ;;
            http://*|https://*) url=$1; shift ;;
            *) shift ;;
        esac
    done
    echo "$url" >> "$TEST_DIR/trace"
    case "$url" in
        *bootstrap.example:8001/admin/v1/server-config)
            body='<host xmlns="http://marklogic.com/manage"><host-id>100</host-id></host>' ;;
        */manage/v2/hosts/*)
            [[ "$CASE" == bootstrap-unavailable ]] && code=503 ;;
        */manage/v2/groups/*)
            if [[ "$CASE" == group-creation-race && ! -f "$TEST_DIR/group-seen" ]]; then
                touch "$TEST_DIR/group-seen"; code=404
            fi ;;
        *localhost:8001/admin/v1/server-config)
            body='<host><host-id>200</host-id><host-name>joiner.example</host-name></host>' ;;
        *bootstrap.example:8001/admin/v1/cluster-config)
            case "$CASE" in
                download-fails) code=500 ;;
                unauthorized) code=401 ;;
                forbidden) code=403 ;;
                transport-fails) printf 000; return 28 ;;
                invalid-zip) body='<error/>' ;;
                truncated-zip) printf 'PK\003\004configuration' > "$output"; printf 200; return 0 ;;
                *) cat "$ZIP_FIXTURE" > "$output"; printf 200; return 0 ;;
            esac ;;
        *localhost:8001/admin/v1/timestamp) body=before ;;
        *localhost:8001/admin/v1/cluster-config)
            echo INSTALL >> "$TEST_DIR/trace"
            code=202
            if [[ "$CASE" == install-fails ]]; then
                code=500
            elif [[ "$CASE" != install-not-committed ]]; then
                cat "$TEST_DIR/hosts-joined.xml" > "$TEST_DIR/hosts.xml"
            fi ;;
        *) echo "Unexpected URL: $url" >&2; return 99 ;;
    esac
    printf '%s' "$body" > "$output"
    printf '%s' "$code"
}
join_cluster_checked joiner.example
`

// realHostsDocument and realHostRecord mirror the layout of hosts.xml written
// by MarkLogic 12: an XML declaration, root attributes, indentation, extra
// host children, self-closing elements and a multi-line certificate.
func realHostsDocument(hosts string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
		`<hosts xsi:schemaLocation="http://marklogic.com/xdmp/hosts hosts.xsd" xml:lang="zxx" ` +
		`timestamp="17951564878147570" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" ` +
		`xmlns="http://marklogic.com/xdmp/hosts">` + "\n" + hosts + "</hosts>\n"
}

func realHostRecord(id, name string) string {
	return "  <host>\n" +
		"    <host-id>" + id + "</host-id>\n" +
		"    <host-name>" + name + "</host-name>\n" +
		"    <host-mode>normal</host-mode>\n" +
		"    <host-mode-description/>\n" +
		"    <group>4248465848067994579</group>\n" +
		"    <bind-port>7999</bind-port>\n" +
		"    <connect-port>7999</connect-port>\n" +
		"    <ssl-certificate>-----BEGIN CERTIFICATE-----\n" +
		"MIICzjCCAbagAwIBAgIJANeviKtsLGemMA0GCSqGSIb3DQEBCwUAMB8xHTAbBgNV\n" +
		"-----END CERTIFICATE-----\n" +
		"</ssl-certificate>\n" +
		"    <ssl-certificate-old/>\n" +
		"    <ssl-certificate-new/>\n" +
		"    <zone/>\n" +
		"  </host>\n"
}

// restrictedPath returns a PATH holding only the tools the join script and
// harness need, plus extra, so tests can simulate an image without unzip or python3.
func restrictedPath(t *testing.T, extra ...string) string {
	t.Helper()
	dir := t.TempDir()
	tools := append([]string{"bash", "cat", "cut", "grep", "head", "mktemp", "paste", "rm", "sed",
		"sleep", "touch", "tr", "wc"}, extra...)
	for _, tool := range tools {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("test requires %s", tool)
		}
		if err := os.Symlink(path, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
