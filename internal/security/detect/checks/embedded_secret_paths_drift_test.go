package checks

import (
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/detect"
)

// pathsGoSensitive reports whether the runtime detector (internal/security,
// paths.go) finds a sensitive file in text.
func pathsGoSensitive(text string) bool {
	for _, det := range security.NewDetector(nil).Scan(text, "").Detections {
		if det.Category == "sensitive_file" {
			return true
		}
	}
	return false
}

// TestFileShapedStricterThanPathsGo keeps the two sensitive-file matchers from
// drifting apart (#2195). paths.go scans tool arguments and keeps bare file
// names its delimiter rule (#2113) accepts; this check scans descriptions and
// schemas and also drops bare identifiers (fileShaped). So on the code shapes
// below, which #2113 taught paths.go to reject, this check must reject them
// too; and the file references below, which have a path shape, both must
// report. If paths.go starts rejecting a new code shape, add it here.
func TestFileShapedStricterThanPathsGo(t *testing.T) {
	c := &EmbeddedSecret{}
	code := []string{
		// The table in issue #2113 and its class (internal/security/paths_code_fp_test.go).
		`(d.issues||[]).map(x => ({k: x.key, l: x.fields.labels}))`,
		`{k:x.key}`,
		`items.map(i => i.key)`,
		`{a:obj.keyboard}`,
		`{id: row.env}`,
		`const home = process.env.HOME`,
		`const debug = process.env["DEBUG"]`,
		`if (e.key === "Enter") { submit() }`,
		`return {key: e.key}`,
		`const k = item.key;`,
		`self.key = key`,
		`for k in d.keys(): pass`,
		`x = obj.keystore.load()`,
		`m.keySet()`,
		`name = row.env_name`,
		`const v = x.envelope`,
		`id = user.key_id`,
		`ks = json.keys`,
		`a.key()`,
		`a.env['X']`,
		`const x = obj?.key`,
		`const y = arr[0].key`,
		`$scope.key`,
		`const z = cfg.key ? 1 : 2`,
		`const v = item.key + suffix`,
		`const bucket = item.key % 16`,
		`if x.env != "prod": pass`,
		`fetch("https://api.example.com/v1/obj.keyboard")`,
		`"/api/users/foo.keys/list"`,
		`path = "/tmp/data.environment"`,
		`url = "https://example.com/a.key/b"`,
	}
	for _, s := range code {
		if pathsGoSensitive(s) {
			t.Errorf("paths.go now reports %q; this list holds only shapes it rejects — move it", s)
			continue
		}
		if sigs := c.Inspect(view("t", s), detect.RegistryView{}); len(sigs) != 0 {
			t.Errorf("paths.go rejects code %q but secret.embedded reports it: %+v", s, sigs)
		}
	}

	files := []string{
		`./certs/server.pem`,
		`"~/.ssh/key.pem"`,
		`cp .env.local /tmp/x`,
		`fs.readFileSync('/etc/tls/server.key', 'utf8')`,
		`C:\certs\server.pfx`,
		`curl https://example.com/backup/server.key`,
		`/app/.env`,
		`openssl x509 -in server.pem -text`,
	}
	for _, s := range files {
		if !pathsGoSensitive(s) {
			t.Errorf("paths.go no longer reports %q", s)
		}
		if sigs := c.Inspect(view("t", s), detect.RegistryView{}); len(sigs) == 0 || !strings.Contains(sigs[0].Detail, "sensitive_file") {
			t.Errorf("paths.go reports %q but secret.embedded does not report a sensitive_file: %+v", s, sigs)
		}
	}
}
