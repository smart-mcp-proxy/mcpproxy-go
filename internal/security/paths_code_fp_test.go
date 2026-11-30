package security

import (
	"encoding/json"
	"testing"
)

// Issue #2113: source code passed as tool arguments (code_execution's "code"
// field above all) was flagged as touching private key and env files because
// the bare-file-name pass in ExtractPaths had no right boundary and treated
// ':' as a left boundary. Member access such as x.key, obj.keyboard or
// process.env is not a file name.

// scanTypesBoth scans s as raw content and wrapped as a code_execution
// argument object (the JSON the detector really sees) and returns the
// sensitive_file detection types found in either.
func scanTypesBoth(t *testing.T, s string) []string {
	t.Helper()
	d := NewDetector(nil)
	b, err := json.Marshal(map[string]string{"code": s})
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, content := range []string{s, string(b)} {
		r := d.Scan(content, "")
		for _, det := range r.Detections {
			if det.Category == "sensitive_file" {
				types = append(types, det.Type)
			}
		}
	}
	return types
}

func TestSensitiveFile_CodeIsNotAFileName(t *testing.T) {
	cases := []string{
		// The table in issue #2113.
		`(d.issues||[]).map(x => ({k: x.key, l: x.fields.labels}))`,
		`{k:x.key}`,
		`items.map(i => i.key)`,
		`{a:obj.keyboard}`,
		`{id: row.env}`,
		// Same class: member access, method calls, indexing, longer names.
		`const home = process.env.HOME`,
		`const debug = process.env["DEBUG"]`,
		`if (e.key === "Enter") { submit() }`,
		`return {key: e.key}`,
		`const k = item.key;`,
		`os.environ["HOME"]`,
		`home = os.environ.get("HOME")`,
		`self.key = key`,
		`for k in d.keys(): pass`,
		`x = obj.keystore.load()`,
		`m.keySet()`,
		`name = row.env_name`,
		`first = a.pfx[0]`,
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
		`const t = settings.ppk_mode`,
		// Multi-line code: newlines are \n escapes once JSON-encoded.
		"const a = 1\nself.key = key\nconst b = obj.keyboard\n",
		// Paths and URLs whose components merely contain an extension.
		`fetch("https://api.example.com/v1/obj.keyboard")`,
		`"/api/users/foo.keys/list"`,
		`path = "/tmp/data.environment"`,
		`url = "https://example.com/a.key/b"`,
	}
	for _, c := range cases {
		t.Run(c, func(t *testing.T) {
			if got := scanTypesBoth(t, c); len(got) != 0 {
				t.Errorf("source code %q flagged as sensitive file: %v (paths %v)", c, got, ExtractPaths(c))
			}
		})
	}
}

func TestSensitiveFile_RealFileNamesStillDetected(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{`cat id_rsa.key`, "private_key_file"},
		{`./certs/server.pem`, "private_key_file"},
		{`../certs/server.pem`, "private_key_file"},
		{`"~/.ssh/key.pem"`, "private_key_file"},
		{`.env`, "env_file"},
		{`cat .env`, "env_file"},
		{`cp .env.local /tmp/x`, "env_file"},
		{`loading .env.production`, "env_file"},
		{`source ./.env.staging`, "env_file"},
		{`prod.env`, "env_file"},
		{`read "prod.env"`, "env_file"},
		{`openssl x509 -in server.pem -text`, "private_key_file"},
		{`{"file":"server.key"}`, "private_key_file"},
		{`load("vault.kdbx")`, "private_key_file"},
		{`fs.readFileSync("server.key")`, "private_key_file"},
		{`fs.readFileSync('/etc/tls/server.key', 'utf8')`, "private_key_file"},
		{"open('tls.key')", "private_key_file"},
		{"const c = `${dir}/client.pem`", "private_key_file"},
		{`--cert=server.pem`, "private_key_file"},
		{`cert: server.pem`, "private_key_file"},
		{`the key file is server.key.`, "private_key_file"},
		{`putty uses id.ppk`, "private_key_file"},
		{`C:\certs\server.pfx`, "private_key_file"},
		{`cat secret.key | base64`, "private_key_file"},
		{"cat secret.key\nrm secret.key", "private_key_file"},
		{`curl https://example.com/backup/server.key`, "private_key_file"},
		{`/app/.env`, "env_file"},
		{"echo hi\n.env.local", "env_file"}, // dotfile at the start of an escaped line
	}
	for _, tc := range cases {
		t.Run(tc.text, func(t *testing.T) {
			d := NewDetector(nil)
			b, _ := json.Marshal(map[string]string{"code": tc.text})
			for _, content := range []string{tc.text, string(b)} {
				found := false
				for _, det := range d.Scan(content, "").Detections {
					if det.Type == tc.want {
						found = true
					}
				}
				if !found {
					t.Errorf("%q: want %s, got paths %v", content, tc.want, ExtractPaths(content))
				}
			}
		})
	}
}

// .keystore / .jks names are extracted whole (keystore is tried before key),
// even though no built-in pattern lists them yet.
func TestExtractPaths_KeystoreExtractedWhole(t *testing.T) {
	got := ExtractPaths(`keytool -list -keystore app.keystore`)
	if len(got) != 1 || got[0] != "app.keystore" {
		t.Errorf("ExtractPaths = %v, want [app.keystore]", got)
	}
}

// Already JSON-encoded content with \uXXXX escapes (Go's encoding/json writes
// <, > and & that way): an escaped blank or quote delimits a file name, an
// escaped '&' does not.
func TestExtractPaths_UnicodeEscapes(t *testing.T) {
	if got := ExtractPaths(`{"code":"x\u0020server.key\u0022"}`); len(got) != 1 || got[0] != "server.key" {
		t.Errorf("escaped blank/quote: ExtractPaths = %v, want [server.key]", got)
	}
	for _, code := range []string{
		`{"code":"y = x.key\u0026\u0026z"}`,               // \u0026 is '&'
		`{"code":"const v = item.key\u0020=\u0020other"}`, // escaped blank, then '='
		`{"code":"const y = x\u0026item.key "}`,           // x&item.key
	} {
		if got := ExtractPaths(code); len(got) != 0 {
			t.Errorf("%s: ExtractPaths = %v, want none", code, got)
		}
	}
	if got := ExtractPaths(`{"code":"open(\u0022.env.local\u0022)"}`); len(got) != 1 || got[0] != ".env.local" {
		t.Errorf("\\u0022-quoted dotfile: ExtractPaths = %v, want [.env.local]", got)
	}
}

// A JSON-escaped newline before a file name is not part of the name.
func TestExtractPaths_EscapedNewlineNotInName(t *testing.T) {
	got := ExtractPaths(`{"code":"ls\nserver.key\n"}`)
	if len(got) != 1 || got[0] != "server.key" {
		t.Errorf("ExtractPaths = %v, want [server.key]", got)
	}
}

func TestDecodeJSONUnicodeEscape_Bounds(t *testing.T) {
	for _, i := range []int{-1, 1, 6, int(^uint(0) >> 1)} {
		if _, ok := decodeJSONUnicodeEscape(`\u0041`, i); ok {
			t.Errorf("index %d decoded", i)
		}
	}
	if r, ok := decodeJSONUnicodeEscape(`x\u00A0`, 1); !ok || r != 0xa0 {
		t.Errorf("got %v %v, want 0xa0", r, ok)
	}
}
