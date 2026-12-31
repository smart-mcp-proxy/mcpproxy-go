package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
)

// policyFakeCore answers the /policy routes the CLI uses and records each
// request (method, path, If-Match, Content-Type, body).
type policyFakeCore struct {
	mu       sync.Mutex
	requests []policyFakeRequest
	putReply func(w http.ResponseWriter)
}

type policyFakeRequest struct {
	Method, Path, IfMatch, ContentType, Body string
}

func newPolicyFakeCore(t *testing.T) *policyFakeCore {
	t.Helper()
	f := &policyFakeCore{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/status" {
			_, _ = w.Write([]byte(`{"success":true,"data":{"running":true}}`))
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, policyFakeRequest{r.Method, r.URL.Path, r.Header.Get("If-Match"), r.Header.Get("Content-Type"), string(body)})
		put := f.putReply
		f.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/policy":
			_, _ = w.Write([]byte(`{"success":true,"data":{"revision":7,"hash":"pr1-x","yaml":"apiVersion: mcpproxy.policy/v1\nprofiles: {}\n"}}`))
		case r.URL.Path == "/api/v1/policy/explain":
			_, _ = w.Write([]byte(`{"success":true,"data":{"verdict":"blocked"}}`))
		case r.URL.Path == "/api/v1/policy/diff":
			_, _ = w.Write([]byte(`{"success":true,"data":{"base_revision":7,"valid":true,"errors":[],"warnings":[],"label":"narrowing"}}`))
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/policy", r.Method == http.MethodPatch:
			if put != nil {
				put(w)
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"data":{"label":"narrowing","revision":{"id":8}}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	withClientDaemon(t, srv.URL)
	return f
}

func (f *policyFakeCore) last(method, path string) *policyFakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.requests) - 1; i >= 0; i-- {
		if f.requests[i].Method == method && f.requests[i].Path == path {
			r := f.requests[i]
			return &r
		}
	}
	return nil
}

func runPolicyREST(t *testing.T, args ...string) (string, error) {
	t.Helper()
	setOutputGlobals(t, "table", false)
	cmd := newPolicyCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func writePolicyFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "policy.yaml")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func TestPolicyShow_FirstLineIsTheRevision(t *testing.T) {
	newPolicyFakeCore(t)
	out, err := runPolicyREST(t, "show")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(out, "# revision: 7\n"), out)
	assert.Contains(t, out, "apiVersion: mcpproxy.policy/v1")
}

func TestPolicyApply_UsesTheFileRevisionAsBase(t *testing.T) {
	f := newPolicyFakeCore(t)
	file := writePolicyFile(t, "# revision: 7\napiVersion: mcpproxy.policy/v1\nprofiles: {}\n")
	out, err := runPolicyREST(t, "apply", file, "--yes")
	require.NoError(t, err)
	assert.Contains(t, out, "revision 8 (narrowing)")
	put := f.last(http.MethodPut, "/api/v1/policy")
	require.NotNil(t, put)
	assert.Equal(t, `"7"`, put.IfMatch)
	assert.Equal(t, "application/yaml", put.ContentType)
	require.NotNil(t, f.last(http.MethodPost, "/api/v1/policy/diff"), "the diff is shown before applying")
}

func TestPolicyApply_NeedsABase(t *testing.T) {
	f := newPolicyFakeCore(t)
	file := writePolicyFile(t, "apiVersion: mcpproxy.policy/v1\nprofiles: {}\n")
	_, err := runPolicyREST(t, "apply", file, "--yes")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--base")
	assert.Nil(t, f.last(http.MethodPut, "/api/v1/policy"))

	_, err = runPolicyREST(t, "apply", file, "--yes", "--base", "head")
	require.NoError(t, err)
	assert.Equal(t, `"7"`, f.last(http.MethodPut, "/api/v1/policy").IfMatch)
}

func TestPolicyApply_ConflictExitsOneAndNamesTheRevision(t *testing.T) {
	f := newPolicyFakeCore(t)
	f.putReply = func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"success":false,"error":"the policy changed since revision 7","code":"revision_conflict","current_revision":9}`))
	}
	file := writePolicyFile(t, "# revision: 7\napiVersion: mcpproxy.policy/v1\nprofiles: {}\n")
	_, err := runPolicyREST(t, "apply", file, "--yes")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "current revision is 9")
	assert.Equal(t, ExitCodeGeneralError, classifyError(err))
}

func TestPolicyApply_InvalidExitsFour(t *testing.T) {
	f := newPolicyFakeCore(t)
	f.putReply = func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"success":false,"error":"policy document is invalid","code":"policy_invalid","errors":[{"path":"/profiles/x","code":"bad","message":"bad"}]}`))
	}
	file := writePolicyFile(t, "# revision: 7\napiVersion: mcpproxy.policy/v1\nprofiles: {}\n")
	_, err := runPolicyREST(t, "apply", file, "--yes")
	require.Error(t, err)
	assert.Equal(t, ExitCodeConfigError, classifyError(err))
	assert.Contains(t, err.Error(), "/profiles/x")
}

func TestPolicyRule_OpsGoToTheHead(t *testing.T) {
	f := newPolicyFakeCore(t)
	_, err := runPolicyREST(t, "rule", "add", "work", "--id", "no-delete", "--effect", "deny", "--tools", "github:delete_*")
	require.NoError(t, err)
	req := f.last(http.MethodPatch, "/api/v1/policy/rules")
	require.NotNil(t, req)
	assert.Equal(t, `"7"`, req.IfMatch)
	var body struct {
		Ops []map[string]any `json:"ops"`
	}
	require.NoError(t, json.Unmarshal([]byte(req.Body), &body))
	require.Len(t, body.Ops, 1)
	assert.Equal(t, "add", body.Ops[0]["op"])
	assert.Equal(t, "work", body.Ops[0]["profile"])

	_, err = runPolicyREST(t, "rule", "rm", "work", "no-delete")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(f.last(http.MethodPatch, "/api/v1/policy/rules").Body), &body))
	assert.Equal(t, "remove", body.Ops[0]["op"])
	assert.Equal(t, "no-delete", body.Ops[0]["id"])
}

func TestPolicyExplain_CandidateSendsTheDocument(t *testing.T) {
	f := newPolicyFakeCore(t)
	file := writePolicyFile(t, "# revision: 7\nversion: mcpproxy.policy/v1\nprofiles:\n  p:\n    servers: [github]\n")
	_, err := runPolicyREST(t, "explain", "--tool", "github:x", "--subject", "profile:p", "--candidate", file)
	require.NoError(t, err)
	req := f.last(http.MethodPost, "/api/v1/policy/explain")
	require.NotNil(t, req)
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(req.Body), &body))
	assert.Equal(t, "github:x", body["tool"])
	assert.NotNil(t, body["document"])

	bad := writePolicyFile(t, "bogus_key: 1\n")
	_, err = runPolicyREST(t, "explain", "--tool", "github:x", "--candidate", bad)
	require.Error(t, err)
	assert.Equal(t, ExitCodeConfigError, classifyError(err))
}

// Round-1/2 review: a rule file is read strictly.
func TestYamlOrJSON_RefusesWhatItCannotReadExactly(t *testing.T) {
	type rule struct {
		Effect string   `json:"effect" yaml:"effect"`
		Tools  []string `json:"tools" yaml:"tools"`
	}
	var ok rule
	if err := yamlOrJSON([]byte(`{"effect":"deny","tools":["a:b"]}`), &ok); err != nil {
		t.Fatalf("valid JSON: %v", err)
	}
	for name, in := range map[string]string{
		"unknown key":     `{"effect":"allow","tools":["a:b"],"arg":{}}`,
		"stray delimiter": `{"effect":"deny","tools":["a:b"]}}`,
		"second value":    `{"effect":"deny","tools":["a:b"]} {}`,
		"second YAML doc": "effect: deny\ntools: [a:b]\n---\neffect: allow\n",
	} {
		var got rule
		if err := yamlOrJSON([]byte(in), &got); err == nil {
			t.Errorf("%s: accepted %+v", name, got)
		}
	}
}

// Inputs the command can refuse itself never reach the core (#2271).
func TestPolicyREST_RefusesBadInputLocally(t *testing.T) {
	big := filepath.Join(t.TempDir(), "args.json")
	require.NoError(t, os.WriteFile(big, []byte(`{"a":"`+strings.Repeat("x", policy.MaxDocumentBytes)+`"}`), 0o600))
	for name, args := range map[string][]string{
		"suggest --apply 0":  {"suggest", "--from", "d1", "--apply", "0"},
		"suggest --apply -1": {"suggest", "--from", "d1", "--apply", "-1"},
		"explain big file":   {"explain", "--tool", "a:b", "--args", "@" + big},
		"rule min nan":       {"rule", "add", "ro", "--id", "r", "--effect", "allow", "--tools", "a:*", "--arg", "n=min:nan"},
		"rule max inf":       {"rule", "add", "ro", "--id", "r", "--effect", "allow", "--tools", "a:*", "--arg", "n=max:inf"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPolicyFakeCore(t)
			_, err := runPolicyREST(t, args...)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "unexpected end of JSON input")
			f.mu.Lock()
			defer f.mu.Unlock()
			require.Empty(t, f.requests)
		})
	}
}
