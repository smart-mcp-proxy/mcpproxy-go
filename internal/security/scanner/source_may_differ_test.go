package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// A server in MXC runs the package from its own folder, and the scanner reads
// the one in the user's cache. The result must say so.
func TestScanSaysThatTheServerRunsAnotherCopy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cached := filepath.Join(home, ".npm", "_npx", "hash", "node_modules", "pkg")
	require.NoError(t, os.MkdirAll(cached, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cached, "package.json"), []byte("{}"), 0o600))

	for mode, want := range map[string]bool{"mxc": true, "none": false} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			svc := NewService(newMockStorage(), NewRegistry(dir, zap.NewNop()), NewDockerRunner(zap.NewNop()), dir, zap.NewNop())
			svc.SetServerInfoProvider(&scanSpyProvider{info: &ServerInfo{
				Name: "srv", Protocol: "stdio", Command: "npx", Args: []string{"-y", "pkg"},
			}})
			svc.SetIsolationModeResolver(func(string) string { return mode })
			svc.SetDeepScan(true, nil)
			job, err := svc.StartScan(context.Background(), "srv", true, nil, "")
			require.NoError(t, err)
			waitForScanIdle(t, svc, "srv")
			require.Equal(t, "npx_cache", job.ScanContext.SourceMethod)
			require.Equal(t, want, job.ScanContext.SourceMayDiffer)
			require.Equal(t, want, job.ScanContext.forScopedReader().SourceMayDiffer)
		})
	}
}

// Without a cached copy the scanner reads the working_dir, which does not hold
// the package either.
func TestScanOfTheWorkingDirSaysThatThePackageMayDiffer(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	svc := NewService(newMockStorage(), NewRegistry(dir, zap.NewNop()), NewDockerRunner(zap.NewNop()), dir, zap.NewNop())
	svc.SetServerInfoProvider(&scanSpyProvider{info: &ServerInfo{
		Name: "srv", Protocol: "stdio", Command: "npx", Args: []string{"-y", "pkg"}, WorkingDir: t.TempDir(),
	}})
	svc.SetIsolationModeResolver(func(string) string { return "mxc" })
	svc.SetDeepScan(true, nil)
	job, err := svc.StartScan(context.Background(), "srv", true, nil, "")
	require.NoError(t, err)
	waitForScanIdle(t, svc, "srv")
	require.Equal(t, "working_dir", job.ScanContext.SourceMethod)
	require.True(t, job.ScanContext.SourceMayDiffer)
}

func TestScannedPackageMayDiffer(t *testing.T) {
	npx := &ServerInfo{Command: "npx", Args: []string{"-y", "pkg"}}
	for _, method := range []string{"npx_cache", "uvx_cache", "npm_pack", "pip_download", "working_dir"} {
		require.True(t, scannedPackageMayDiffer("mxc", method, npx), method)
		require.False(t, scannedPackageMayDiffer("sandbox", method, npx), method)
	}
	node := &ServerInfo{Command: "node", Args: []string{"server.js"}}
	require.False(t, scannedPackageMayDiffer("mxc", "working_dir", node), "the server runs these files")
}
