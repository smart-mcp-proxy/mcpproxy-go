package scanner

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/hash"
)

type admitAll struct{ mockUnquarantinerForAdmission }

type mockUnquarantinerForAdmission struct{ approved []string }

func (m *mockUnquarantinerForAdmission) UnquarantineServer(name string) error {
	m.approved = append(m.approved, name)
	return nil
}

func (m *mockUnquarantinerForAdmission) CheckAdmissionContracts(string, map[string][]string) error {
	return nil
}

// Spec 137 FR-010: only a completed, clean and complete in-process baseline of
// the job itself is admission evidence.
func TestAdmitScannedServer_Evidence(t *testing.T) {
	good := func() *ScanJob {
		return &ScanJob{ID: "j1", ServerName: "srv", Status: ScanJobStatusCompleted, ScanPass: ScanPassSecurityScan,
			Admission: &AdmissionEvidence{Verdict: "clean", Complete: true, BundleDigest: CurrentBundleDigest(), Generation: ServingGeneration()}}
	}
	cases := map[string]struct {
		change func(*ScanJob)
		want   string
	}{
		"external scanners only": {func(j *ScanJob) { j.Admission = nil }, "no result of the built-in tool scanner"},
		"dry run":                {func(j *ScanJob) { j.DryRun = true }, "only a completed security scan"},
		"failed":                 {func(j *ScanJob) { j.Status = ScanJobStatusFailed }, "only a completed security scan"},
		"supply chain pass":      {func(j *ScanJob) { j.ScanPass = ScanPassSupplyChainAudit }, "only a completed security scan"},
		"warnings":               {func(j *ScanJob) { j.Admission.Verdict = "warnings" }, "not clean and complete"},
		"incomplete":             {func(j *ScanJob) { j.Admission.Complete = false }, "not clean and complete"},
		"another bundle":         {func(j *ScanJob) { j.Admission.BundleDigest = "other" }, "another signature bundle"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			svc, _, _ := newCachedScanService(t, &cachedScanProvider{info: &ServerInfo{Name: "srv"}})
			un := &admitAll{}
			svc.SetServerUnquarantiner(un)
			job := good()
			tc.change(job)
			require.ErrorContains(t, svc.AdmitScannedServer(context.Background(), job), tc.want)
			assert.Empty(t, un.approved)
		})
	}
}

func TestAdmissionContracts_MatchTheStoredRecord(t *testing.T) {
	yes := true
	got, ok := admissionContracts([]byte(`{"tools":[
		{"name":"a","description":"A","inputSchema":{"type":"object","properties":{}},"annotations":{"readOnlyHint":true}},
		{"name":"a","description":"A2","inputSchema":null,"outputSchema":{"b":1,"a":2}}]}`))
	require.True(t, ok)
	assert.Equal(t, map[string][]string{"a": {
		hash.ToolAdmissionDigest("A", "", "", hash.SafetyHints(&yes, nil, nil, nil)),
		hash.ToolAdmissionDigest("A2", "null", `{"a":2,"b":1}`, ""),
	}}, got)

	for _, bad := range []string{`{`, `{"tools":[]}`, `{"tools":[{"description":"no name"}]}`} {
		_, ok := admissionContracts([]byte(bad))
		assert.False(t, ok, bad)
	}
}
