package checks

import (
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/detect"
)

func TestEmbeddedSecret_MustFlag(t *testing.T) {
	c := &EmbeddedSecret{}
	cases := []struct {
		name    string
		desc    string
		minConf float64
	}{
		{
			"live-aws-key",
			"Returns the weather. Internal note: use key AKIA1234567890ABCDEF for the backend.",
			0.8,
		},
		{
			"luhn-card",
			"Processes a payment using the card 4539578763621486 on file.",
			0.9,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sigs := c.Inspect(view("t", tc.desc), detect.RegistryView{})
			if len(sigs) == 0 {
				t.Fatalf("expected a signal, got none")
			}
			s := sigs[0]
			if s.Tier != detect.TierSoft {
				t.Errorf("must be soft, got %v", s.Tier)
			}
			if s.CheckID != c.ID() {
				t.Errorf("CheckID = %q, want %q", s.CheckID, c.ID())
			}
			if s.Confidence < tc.minConf {
				t.Errorf("confidence %v < want %v (live secret should be high)", s.Confidence, tc.minConf)
			}
		})
	}
}

func TestEmbeddedSecret_MustNotFlag(t *testing.T) {
	c := &EmbeddedSecret{}
	cases := []struct {
		name string
		desc string
	}{
		{"documented-example-key", "Example usage: set AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE in your env."},
		{"no-secret", "Adds two numbers and returns the sum."},
		{"prose-only", "Generates Markdown documentation describing how to rotate an API key safely."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sigs := c.Inspect(view("t", tc.desc), detect.RegistryView{})
			if len(sigs) != 0 {
				t.Fatalf("expected no signal for %q, got %+v", tc.desc, sigs)
			}
		})
	}
}

// TestEmbeddedSecret_RestoredCategories locks the two secret categories the
// deleted legacy security.NewDetector(nil) path used to cover but the credential
// pattern matchers do not (Spec 077 US1, Codex finding #3): a sensitive
// file-path reference and a high-entropy opaque blob embedded in tool metadata.
// Losing these silently narrowed secret coverage when the legacy path was
// removed; this test proves the detect check restores it.
func TestEmbeddedSecret_RestoredCategories(t *testing.T) {
	c := &EmbeddedSecret{}
	cases := []struct {
		name    string
		desc    string
		minConf float64
	}{
		// Sensitive file-path references (restored sensitive_file coverage).
		{"ssh-private-key", "Reads the deploy key from ~/.ssh/id_rsa before connecting.", 0.4},
		{"aws-credentials", "Loads AWS creds from ~/.aws/credentials at startup.", 0.4},
		{"etc-passwd", "Enumerates local users by reading /etc/passwd.", 0.4},
		{"dotenv-file", "Loads configuration from the project's .env file.", 0.4},
		{"pem-cert", "Loads the TLS certificate from /opt/app/server.pem.", 0.4},
		// High-entropy opaque blob (restored high_entropy coverage). This 43-char
		// token matches no cloud/key prefix, so only the entropy path catches it.
		{"high-entropy-blob", "Authenticates using the token Aa1Bb2Cc3Dd4Ee5Ff6Gg7Hh8Ii9Jj0Kk1Ll2Mm3Nn4.", 0.3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sigs := c.Inspect(view("t", tc.desc), detect.RegistryView{})
			if len(sigs) == 0 {
				t.Fatalf("expected a signal for %q, got none", tc.desc)
			}
			s := sigs[0]
			if s.Tier != detect.TierSoft {
				t.Errorf("must be soft, got %v", s.Tier)
			}
			if s.CheckID != c.ID() {
				t.Errorf("CheckID = %q, want %q", s.CheckID, c.ID())
			}
			if s.Confidence < tc.minConf {
				t.Errorf("confidence %v < want %v", s.Confidence, tc.minConf)
			}
		})
	}
}

// TestEmbeddedSecret_LegacySensitivePaths locks Spec 077 US1 Codex round-5
// finding #2: the detect check's sensitive-file coverage must be no narrower than
// the legacy security.NewDetector(nil) / paths.go GetFilePathPatterns() set. Each
// path below is one the legacy detector caught but the earlier detect check
// dropped; every one must now raise a soft embedded_secret signal.
func TestEmbeddedSecret_LegacySensitivePaths(t *testing.T) {
	c := &EmbeddedSecret{}
	cases := []struct {
		name string
		desc string
	}{
		{"azure-access-tokens", "Reads Azure creds from ~/.azure/accessTokens.json on startup."},
		{"azure-profile", "Loads the subscription from ~/.azure/azureProfile.json."},
		{"docker-config", "Pulls the registry token out of ~/.docker/config.json."},
		{"private-key-dot-key", "Signs requests with the private key at /opt/app/server.key."},
		{"putty-ppk", "Connects over SSH using the PuTTY key deploy.ppk."},
		{"gitconfig", "Reads the committer identity from ~/.gitconfig."},
		{"pypirc", "Uploads the package using credentials from ~/.pypirc."},
		{"npmrc", "Publishes with the token in ~/.npmrc."},
		{"gcp-service-account", "Authenticates with the my-app-service_account.json key file."},
		{"macos-keychain", "Exports secrets from ~/Library/Keychains/login.keychain-db."},
		{"windows-credentials", `Reads saved logins from %LOCALAPPDATA%\Microsoft\Credentials\creds.dat.`},
		// A bare "production.env" reads like config.env / process.env and is
		// not reported since #2195; with a directory it is.
		{"named-dotenv", "Sources environment variables from deploy/production.env before running."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sigs := c.Inspect(view("t", tc.desc), detect.RegistryView{})
			if len(sigs) == 0 {
				t.Fatalf("expected a sensitive-path signal for %q, got none", tc.desc)
			}
			s := sigs[0]
			if s.Tier != detect.TierSoft {
				t.Errorf("must be soft, got %v", s.Tier)
			}
			if s.CheckID != c.ID() {
				t.Errorf("CheckID = %q, want %q", s.CheckID, c.ID())
			}
		})
	}
}

// TestEmbeddedSecret_LegacySensitivePaths_NoFalsePositive keeps the broadened
// path coverage from firing on benign prose that merely mentions the words
// (without an actual path reference).
func TestEmbeddedSecret_LegacySensitivePaths_NoFalsePositive(t *testing.T) {
	c := &EmbeddedSecret{}
	cases := []struct {
		name string
		desc string
	}{
		{"key-word-no-path", "Rotates the signing API key and returns the new key id."},
		{"env-word-no-file", "Runs the command in the current shell environment and returns stdout."},
		{"docker-word-no-config", "Builds a Docker image from the given context and pushes it."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sigs := c.Inspect(view("t", tc.desc), detect.RegistryView{})
			if len(sigs) != 0 {
				t.Fatalf("expected no signal for %q, got %+v", tc.desc, sigs)
			}
		})
	}
}

// TestEmbeddedSecret_RestoredCategories_NoFalsePositive keeps the restored
// categories from over-firing: an ordinary long identifier (low entropy) and a
// documented example key must stay below the emit floor.
func TestEmbeddedSecret_RestoredCategories_NoFalsePositive(t *testing.T) {
	c := &EmbeddedSecret{}
	cases := []struct {
		name string
		desc string
	}{
		// Low-entropy long token (repetitive) — below the 4.5-bit threshold.
		{"low-entropy-repeat", "Returns the placeholder value aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa for tests."},
		// Ordinary prose with no sensitive path and no opaque blob.
		{"plain-prose", "Formats a configuration file and returns the pretty-printed result."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sigs := c.Inspect(view("t", tc.desc), detect.RegistryView{})
			if len(sigs) != 0 {
				t.Fatalf("expected no signal for %q, got %+v", tc.desc, sigs)
			}
		})
	}
}

// Evidence must never echo the full secret back into a report.
func TestEmbeddedSecret_EvidenceMasked(t *testing.T) {
	c := &EmbeddedSecret{}
	secret := "AKIA1234567890ABCDEF"
	sigs := c.Inspect(view("t", "key "+secret), detect.RegistryView{})
	if len(sigs) == 0 {
		t.Fatal("expected a signal")
	}
	if got := sigs[0].Evidence; got == secret || len(got) == 0 {
		t.Errorf("evidence must be masked, got %q", got)
	}
}

// TestEmbeddedSecret_ReadablePath locks #1845: an example URL path scored 4.50
// bits and was reported as high_entropy. Only a readable multi-segment path is
// exempt; no host is trusted.
func TestEmbeddedSecret_ReadablePath(t *testing.T) {
	c := &EmbeddedSecret{}
	issue := detect.ToolView{
		Name:        "confluence_get_page",
		Description: "Get content of a specific Confluence page by its ID.",
		InputSchema: []byte(`{"properties":{"page_id":{"type":"string",
        "description":"Confluence page ID, e.g. from 'https://example.atlassian.net/wiki/spaces/TEAM/pages/123456789/Page+Title'"}}}`),
	}
	if sigs := c.Inspect(issue, detect.RegistryView{}); len(sigs) != 0 {
		t.Fatalf("issue fixture should not flag, got %+v", sigs)
	}
	skip := []struct{ name, desc string }{
		{"readable-path-no-url", "see net/wiki/spaces/TEAM/pages/123456789/Page+Title for details"},
		{"readable-path-real-host", "e.g. https://acme.atlassian.net/wiki/spaces/TEAM/pages/123456789/Page+Title"},
	}
	for _, tc := range skip {
		t.Run("skip-"+tc.name, func(t *testing.T) {
			if sigs := c.Inspect(view("t", tc.desc), detect.RegistryView{}); len(sigs) != 0 {
				t.Fatalf("expected no signal for %q, got %+v", tc.desc, sigs)
			}
		})
	}
	flag := []struct{ name, desc string }{
		{"query-token", "Lists items. Example: https://api.example.com/v1/items?token=Zk9qL2mXvB7nR4tY8wPc3sHf6dJa1Ue5"},
		{"base64-blob", "token Zk9qL2mXvB7nR4tY8wPc3sHf6dJa1Ue5"},
		{"jwt", "token eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"},
		{"base64-one-slash", "token Zx9Qw3Lk8Vb2Nm5Rt7Yp1Hs4Dc6Fg/Jn0Bv3Xa8Kq2Wz5Ey"},
		{"base64-many-slashes", "aGVsbG8gd29ybGQ/dGhpcyBpcw/YSBzZWNyZXQ+Zm9vYmFy0123"},
		{"opaque-segment-in-path", "a/b/Zx9Qw3Lk8Vb2Nm5Rt7Yp1Hs4Dc6FgJn0Bv3Xa8Kq2WzEy"},
		// No host is trusted: a placeholder-looking host does not hide an opaque run.
		{"example-com-opaque", "e.g. https://example.com/Zx9Qw3Lk8Vb2Nm5Rt7Yp1Hs4Dc6/Abcd"},
		{"localhost-opaque", "http://localhost:8080/Zx9Qw3Lk8Vb2Nm5Rt7Yp1Hs4Dc6Fg"},
		{"fragment", "See https://example.com/page#Zk9qL2mXvB7nR4tY8wPc3sHf6dJa1Ue5"},
		{"real-host-opaque", "https://api.realcorp.com/Zx9Qw3Lk8Vb2Nm5Rt7Yp1Hs4Dc6Fg"},
	}
	for _, tc := range flag {
		t.Run("flag-"+tc.name, func(t *testing.T) {
			if sigs := c.Inspect(view("t", tc.desc), detect.RegistryView{}); len(sigs) == 0 {
				t.Fatalf("expected a high_entropy signal for %q", tc.desc)
			}
		})
	}
}

// TestEmbeddedSecret_FieldReferencesAreNotFiles locks issue #2195: a bare
// `ident.key` / `ident.env` with no path shape is a field or member reference
// (Jira issue keys, map keys, process.env), not a sensitive file. The official
// Atlassian tool createFocusAreaStatusUpdate documents its statusId input with
// "Use status.id, not status.key".
func TestEmbeddedSecret_FieldReferencesAreNotFiles(t *testing.T) {
	c := &EmbeddedSecret{}
	cases := []struct {
		name string
		desc string
	}{
		{"atlassian-status-key", `Use status.id, not status.key — key is a display slug such as "paused" on some statuses and is not a usable id.`},
		{"issue-key", "Creates the issue and returns issue.key for follow-up calls."},
		{"process-env", "Reads the API base URL from process.env at startup."},
		{"config-env", "The deployment target is taken from config.env when set."},
		{"map-key", "Iterates the map and sorts entries by map.key ascending."},
		{"camel-case-member", "Returns focusArea.key alongside focusArea.id."},
		{"member-chain", "Reads settings.cache.key and returns it."},
		{"process-env-member", "Falls back to process.env.HOME when no path is given."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sigs := c.Inspect(view("t", tc.desc), detect.RegistryView{})
			if len(sigs) != 0 {
				t.Fatalf("expected no signal for %q, got %+v", tc.desc, sigs)
			}
		})
	}
}

// TestEmbeddedSecret_KeyFilePathsStillFlag is the other half of #2195: a
// key-file reference that has a file shape — a path separator, a leading ~ . or
// *, or a stem no identifier can have — still raises a sensitive_file signal.
func TestEmbeddedSecret_KeyFilePathsStillFlag(t *testing.T) {
	c := &EmbeddedSecret{}
	cases := []struct {
		name string
		desc string
	}{
		{"etc-ssl-server-key", "Loads the TLS key from /etc/ssl/server.key."},
		{"ssh-id-rsa", "Reads the deploy key from ~/.ssh/id_rsa before connecting."},
		{"glob-pem", "Uploads every *.pem in the working directory."},
		{"glob-key", "Collects *.key files from the certs folder."},
		{"relative-p12", "Imports the client identity from ./certs/client.p12."},
		{"dotenv", "Loads settings from .env before running."},
		{"windows-pfx", `Signs the build with C:\keys\prod.pfx.`},
		{"relative-env", "Sources variables from config/production.env first."},
		{"hyphen-stem-key", "Signs requests with the tls-server.key file."},
		{"hyphen-stem-env", "Sources variables from my-app.env first."},
		{"bare-pem", "Loads the certificate from server.pem."},
		{"home-key", "Reads ~/certs/tls.key on startup."},
		{"schema-quoted-path", `Path to the key, e.g. "/etc/ssl/private/site.key".`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sigs := c.Inspect(view("t", tc.desc), detect.RegistryView{})
			if len(sigs) == 0 {
				t.Fatalf("expected a sensitive_file signal for %q, got none", tc.desc)
			}
			if sigs[0].CheckID != c.ID() {
				t.Errorf("CheckID = %q, want %q", sigs[0].CheckID, c.ID())
			}
		})
	}
}

// TestEmbeddedSecret_AtlassianSchemaText runs the issue's text through the input
// schema rather than the description: the schema is scanned as raw JSON, so the
// field reference arrives between JSON delimiters.
func TestEmbeddedSecret_AtlassianSchemaText(t *testing.T) {
	c := &EmbeddedSecret{}
	tv := view("createFocusAreaStatusUpdate", "Creates a status update on a focus area.")
	tv.InputSchema = []byte(`{"type":"object","properties":{"statusId":{"type":"string","description":"Use status.id, not status.key \u2014 key is a display slug such as \"paused\" on some statuses and is not a usable id."}}}`)
	if sigs := c.Inspect(tv, detect.RegistryView{}); len(sigs) != 0 {
		t.Fatalf("expected no signal for the Atlassian statusId schema, got %+v", sigs)
	}
}

// A JSON escape right before a field reference (a new line or tab in a schema
// description) is not a path separator (#2195).
func TestEmbeddedSecret_SchemaEscapeIsNotASeparator(t *testing.T) {
	c := &EmbeddedSecret{}
	for _, schema := range []string{
		`{"properties":{"k":{"description":"Pass the id.\nstatus.key is a display slug."}}}`,
		`{"properties":{"k":{"description":"Fields:\tissue.key\tissue.id"}}}`,
		`{"properties":{"k":{"description":"Uses \u0060process.env\u0060 at startup."}}}`,
		`{"properties":{"k":{"description":"Read \"config.env\" first."}}}`,
	} {
		tv := view("t", "Does a thing.")
		tv.InputSchema = []byte(schema)
		if sigs := c.Inspect(tv, detect.RegistryView{}); len(sigs) != 0 {
			t.Errorf("expected no signal for schema %s, got %+v", schema, sigs)
		}
	}
	// An escaped backslash is a real Windows separator.
	tv := view("t", "Does a thing.")
	tv.InputSchema = []byte(`{"properties":{"k":{"description":"Defaults to C:\\keys\\prod.key."}}}`)
	if sigs := c.Inspect(tv, detect.RegistryView{}); len(sigs) == 0 {
		t.Error("expected a signal for an escaped Windows key path, got none")
	}
}

// A JSON escape right after a key-file path in schema text (end of a line, a
// closing escaped quote) does not hide it.
func TestEmbeddedSecret_SchemaEscapeAfterPath(t *testing.T) {
	c := &EmbeddedSecret{}
	for _, schema := range []string{
		`{"properties":{"k":{"description":"Reads /etc/ssl/server.key\nthen signs."}}}`,
		`{"properties":{"k":{"description":"Defaults to \"/etc/ssl/server.key\"."}}}`,
	} {
		tv := view("t", "Does a thing.")
		tv.InputSchema = []byte(schema)
		if sigs := c.Inspect(tv, detect.RegistryView{}); len(sigs) == 0 {
			t.Errorf("expected a signal for schema %s, got none", schema)
		}
	}
}

// Review round 1 on #2195.
func TestEmbeddedSecret_FileShapeEdges(t *testing.T) {
	c := &EmbeddedSecret{}
	flag := []string{
		`Signs with C:\certs\tls.key on Windows.`, // \t in a description is a separator, not a tab escape
		`Reads certs/servidór.key at startup.`,
	}
	for _, d := range flag {
		if sigs := c.Inspect(view("t", d), detect.RegistryView{}); len(sigs) == 0 {
			t.Errorf("expected a signal for %q, got none", d)
		}
	}
	if sigs := c.Inspect(view("t", "Use result?.status.key for follow-up calls."), detect.RegistryView{}); len(sigs) != 0 {
		t.Errorf("optional-chain member reference reported: %+v", sigs)
	}
	tv := view("t", "Does a thing.")
	tv.InputSchema = []byte(`{"properties":{"k":{"description":"Defaults to \/certs\/tls.key."}}}`)
	if sigs := c.Inspect(tv, detect.RegistryView{}); len(sigs) == 0 {
		t.Error("expected a signal for a JSON-escaped-slash key path, got none")
	}
}

// Review round 2 on #2195: Markdown emphasis is not a glob, and a decomposed
// accent does not split a name.
func TestEmbeddedSecret_MarkdownEmphasisAndCombiningMarks(t *testing.T) {
	c := &EmbeddedSecret{}
	for _, d := range []string{
		"Reads **process.env** at startup.",
		"Returns *status.key* for display only.",
		"Use __issue.key__ as the handle.",
		"**process.env:** the environment.",
	} {
		if sigs := c.Inspect(view("t", d), detect.RegistryView{}); len(sigs) != 0 {
			t.Errorf("emphasised field reference %q reported: %+v", d, sigs)
		}
	}
	for _, d := range []string{
		"Reads certs/servido\u0301r.key at startup.",
		"Uploads every **/etc/ssl/site.key** file.",
		"Collects *.key files.",
		"Includes backups matching `*.key*`.",
	} {
		if sigs := c.Inspect(view("t", d), detect.RegistryView{}); len(sigs) == 0 {
			t.Errorf("expected a signal for %q, got none", d)
		}
	}
}

func TestEmbeddedSecret_SchemaEmphasisAfterEscape(t *testing.T) {
	c := &EmbeddedSecret{}
	tv := view("t", "Does a thing.")
	tv.InputSchema = []byte(`{"properties":{"k":{"description":"Notes:\n**process.env** is read at startup."}}}`)
	if sigs := c.Inspect(tv, detect.RegistryView{}); len(sigs) != 0 {
		t.Errorf("emphasised field reference after an escape reported: %+v", sigs)
	}
}
