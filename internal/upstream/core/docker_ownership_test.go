package core

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shellwrap"
)

// Spec 105 FR-007 (gap FR007-G5, research D9): every Docker cleanup path —
// ensureNoExistingContainers on connect, the disconnect name-pattern fallback
// and the image-name fallback — must touch only containers canonically owned
// by this server: label com.mcpproxy.server=<raw name> AND name matching
// ^mcpproxy-<sanitised>-[a-z0-9]{4}$. On HEAD `docker ps --filter
// name=mcpproxy-a-` is a substring match with no Go-side predicate, so server
// `a` rm -f'd hidden `a-b`'s live container and wrote its id and name into
// a's per-server log; the image-name fallback killed any container sharing
// the image. Foreign containers must be neither removed nor logged.

// ---------------------------------------------------------------------------
// Fake docker: a sh+awk shim (no re-exec of the race-instrumented test
// binary, which costs ~1s per call). It appends every invocation to the
// invocation log, answers `ps` from a TSV fixture honouring
// --filter name=<ERE> / id=<prefix> / label=<k>[=<v>] and --format templates ({{.ID}},
// {{.Names}}, {{.Image}}, {{.Status}}, {{.CreatedAt}}, {{.Labels}},
// {{.Label "k"}}), and exits 0 for rm/stop/kill/version unless the verb is
// listed in the fail file (failVerbs). A `ps.tsv.next` fixture replaces the
// fixture after the Nth `ps` answers (swapFixtureAfterPs), so the daemon's
// state can change between a listing and the mutation that follows it.
// ---------------------------------------------------------------------------

// fakeContainer is one `docker ps` row of the fixture.
type fakeContainer struct {
	ID     string
	Name   string
	Image  string
	Status string
	Labels map[string]string
}

// fakeDocker is one installed fake docker: the invocation log, the `ps`
// fixture file the shim reads, and the file whose text makes `docker run`
// fail (printed to stderr, exit 125 — the docker CLI's own status for a
// daemon error) when non-empty.
type fakeDocker struct {
	logPath    string
	psPath     string
	runErrPath string
	failPath   string
	runCIDPath string
}

// failVerbs makes every later invocation of the listed docker verbs (stop,
// kill, rm, ...) exit 1 without output.
func (fd *fakeDocker) failVerbs(t *testing.T, verbs ...string) {
	t.Helper()
	require.NoError(t, os.WriteFile(fd.failPath, []byte(strings.Join(verbs, " ")+"\n"), 0o600))
}

// swapFixtureAfterPs makes the shim answer the first n `ps` invocations from
// the current fixture and every later one from containers — the state of
// the daemon after another client changed it in between.
func (fd *fakeDocker) swapFixtureAfterPs(t *testing.T, n int, containers []fakeContainer) {
	t.Helper()
	require.NoError(t, os.WriteFile(fd.psPath+".next", fakeFixtureTSV(containers), 0o600))
	require.NoError(t, os.WriteFile(fd.psPath+".swapcount", []byte(fmt.Sprintf("%d\n", n)), 0o600))
}

// runWritesCID makes every later `docker run` create container cid, write
// its id to the --cidfile and keep running, like a docker client attached to
// its container; `inspect` then reports that --cidfile as the container's.
// The client logs "TERM" when it is told to stop.
func (fd *fakeDocker) runWritesCID(t *testing.T, cid string) {
	t.Helper()
	require.NoError(t, os.WriteFile(fd.runCIDPath, []byte(cid+"\n"), 0o600))
}

// runWritesCIDLate makes `docker run` write the --cidfile only when the
// client is told to stop: the container was created while it stopped.
func (fd *fakeDocker) runWritesCIDLate(t *testing.T) {
	t.Helper()
	require.NoError(t, os.WriteFile(fd.runCIDPath+".late", nil, 0o600))
}

// runForgesCID makes `docker run` write foreign to its --cidfile instead of
// the id of the container it created, as code in a container that mounts
// the file's directory could; foreignCIDFile is the --cidfile Docker reports
// for foreign.
func (fd *fakeDocker) runForgesCID(t *testing.T, foreign, foreignCIDFile string) {
	t.Helper()
	require.NoError(t, os.WriteFile(fd.runCIDPath+".forge", []byte(foreign+"\n"), 0o600))
	fd.created(t, foreign, foreignCIDFile)
}

// created records container id as created with cidFile, for `inspect`.
func (fd *fakeDocker) created(t *testing.T, id, cidFile string) {
	t.Helper()
	f, err := os.OpenFile(fd.runCIDPath+".created", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = fmt.Fprintf(f, "%s\t%s\n", id, cidFile)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

// stopEnv returns MCPPROXY_FAKE_DOCKER_MARK as each `docker stop` saw it.
func (fd *fakeDocker) stopEnv(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(fd.logPath + ".env")
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// failRunWith makes every `docker run` print stderr and exit 125.
func (fd *fakeDocker) failRunWith(t *testing.T, stderr string) {
	t.Helper()
	require.NoError(t, os.WriteFile(fd.runErrPath, []byte(stderr+"\n"), 0o600))
}

const fakeDockerShim = `#!/bin/sh
LOG=%s
PS=%s
RUNERR=%s
FAIL=%s
RUNCID=%s
printf '%%s\n' "$*" >> "$LOG"
[ "$1" = stop ] && printf '%%s\n' "$MCPPROXY_FAKE_DOCKER_MARK" >> "$LOG.env"
if [ "$1" = run ] && [ -s "$RUNERR" ]; then cat "$RUNERR" >&2; exit 125; fi
if [ "$1" = run ] && [ -s "$RUNCID" ]; then
  read -r cid < "$RUNCID"
  for a in "$@"; do [ "$prev" = --cidfile ] && cidf="$a"; prev="$a"; done
  printf '%%s\t%%s\n' "$cid" "$cidf" >> "$RUNCID.created"
  written="$cid"
  [ -s "$RUNCID.forge" ] && read -r written < "$RUNCID.forge"
  if [ -f "$RUNCID.late" ]; then
    trap 'printf "%%s" "$written" > "$cidf"; printf "TERM\n" >> "$LOG"; exit 143' TERM
  else
    printf '%%s' "$written" > "$cidf"
    trap 'printf "TERM\n" >> "$LOG"; exit 143' TERM
  fi
  printf 'ready\n' >> "$RUNCID.ready"
  sleep 60 &
  wait $!
  exit 0
fi
if [ -f "$FAIL" ]; then
  read -r failverbs < "$FAIL"
  case " $failverbs " in *" $1 "*) exit 1 ;; esac
fi
if [ "$1" = inspect ]; then
  if [ -p "$RUNCID.blocked" ]; then echo blocked > "$RUNCID.blocked"; read -r x < "$RUNCID.release"; fi
  for a in "$@"; do last="$a"; done
  awk -F'\t' -v id="$last" '$1 == id { p = $2 } END { if (p == "") exit 1; print p }' "$RUNCID.created" 2>/dev/null && exit 0
  printf 'Error: No such object: %%s\n' "$last" >&2
  exit 1
fi
[ "$1" = wait ] && exit 1 # still running
[ "$1" = ps ] || exit 0
shift
format='{{.ID}}	{{.Names}}'
namefilter=''
idfilter=''
labelkey=''
labelval=''
labelset=0
while [ $# -gt 0 ]; do
  case "$1" in
    --format) format="$2"; shift 2 ;;
    --filter|-f)
      case "$2" in
        name=*) namefilter="${2#name=}" ;;
        id=*) idfilter="${2#id=}" ;;
        label=*)
          l="${2#label=}"
          labelkey="${l%%%%=*}"
          case "$l" in *=*) labelval="${l#*=}"; labelset=1 ;; esac
          ;;
      esac
      shift 2 ;;
    *) shift ;;
  esac
done
if [ -n "$MCPPROXY_FAKE_DOCKER_IGNORE_FILTERS" ]; then namefilter=''; idfilter=''; labelkey=''; fi
awk -F'\t' -v fmt="$format" -v nf="$namefilter" -v idf="$idfilter" -v lk="$labelkey" -v lv="$labelval" -v ls="$labelset" '
function repl(s, lit, val,    i, out) {
  out = ""
  while ((i = index(s, lit)) > 0) { out = out substr(s, 1, i - 1) val; s = substr(s, i + length(lit)) }
  return out s
}
{
  if (nf != "" && $2 !~ nf) next
  if (idf != "" && index(idf, $1) != 1 && index($1, idf) != 1) next
  delete labels
  n = split($5, pairs, ",")
  for (i = 1; i <= n; i++) { eq = index(pairs[i], "="); if (eq > 0) labels[substr(pairs[i], 1, eq - 1)] = substr(pairs[i], eq + 1) }
  if (lk != "") { if (!(lk in labels)) next; if (ls && labels[lk] != lv) next }
  out = fmt
  out = repl(out, "{{.ID}}", $1)
  out = repl(out, "{{.Names}}", $2)
  out = repl(out, "{{.Image}}", $3)
  out = repl(out, "{{.Status}}", $4)
  out = repl(out, "{{.CreatedAt}}", "2026-09-16 00:00:00 +0000 UTC")
  out = repl(out, "{{.Labels}}", $5)
  while (match(out, /\{\{\.Label "[^"]*"\}\}/)) {
    key = substr(out, RSTART + 10, RLENGTH - 13)
    out = substr(out, 1, RSTART - 1) labels[key] substr(out, RSTART + RLENGTH)
  }
  print out
}' "$PS"
if [ -f "$PS.next" ]; then
  n=1
  [ -f "$PS.swapcount" ] && read -r n < "$PS.swapcount"
  n=$((n - 1))
  if [ "$n" -le 0 ]; then mv "$PS.next" "$PS"; rm -f "$PS.swapcount"; else printf '%%s\n' "$n" > "$PS.swapcount"; fi
fi
`

// installFakeDocker writes the shim, points the REAL resolver at it
// (SetWellKnownDockerPathsForTest + ResetDockerPathCacheForTest, the seams
// gap-map §7 names) and empties PATH so nothing else can resolve.
func installFakeDocker(t *testing.T, containers []fakeContainer) *fakeDocker {
	t.Helper()
	if runtime.GOOS == osWindows {
		t.Skip("unix shell shim")
	}
	dir := t.TempDir()
	fd := &fakeDocker{
		logPath:    filepath.Join(dir, "invocations.log"),
		psPath:     filepath.Join(dir, "ps.tsv"),
		runErrPath: filepath.Join(dir, "run.stderr"),
		failPath:   filepath.Join(dir, "fail.verbs"),
		runCIDPath: filepath.Join(dir, "run.cid"),
	}
	require.NoError(t, os.WriteFile(fd.psPath, fakeFixtureTSV(containers), 0o600))

	shim := filepath.Join(dir, "docker")
	script := fmt.Sprintf(fakeDockerShim, dockerShellQuote(fd.logPath), dockerShellQuote(fd.psPath), dockerShellQuote(fd.runErrPath), dockerShellQuote(fd.failPath), dockerShellQuote(fd.runCIDPath))
	require.NoError(t, os.WriteFile(shim, []byte(script), 0o755))

	// PATH must expose sh and awk (the shim needs them) but never a real
	// docker: /usr/bin holds one on Ubuntu runners, and the resolver's PATH
	// lookup would win over the well-known seam below. Build a PATH dir that
	// links only the tools the shim uses.
	toolDir := filepath.Join(dir, "path")
	require.NoError(t, os.Mkdir(toolDir, 0o755))
	for _, tool := range []string{"sh", "awk", "printf", "cat", "mv", "rm", "sleep"} {
		if real, err := exec.LookPath(tool); err == nil {
			require.NoError(t, os.Symlink(real, filepath.Join(toolDir, tool)))
		}
	}
	t.Setenv("PATH", toolDir)
	t.Setenv("SHELL", "/nonexistent/shell-must-not-be-invoked")
	// On Linux the spawn keeps the login-shell wrap unless the daemon env is
	// already in the process env (dockerDaemonEnvGuaranteed); a runner
	// without DOCKER_HOST (the Landlock job) would then exec the poisoned
	// SHELL above and fail at start instead of running the shim. Pin the
	// direct-exec path so every job exercises the same lifecycle sites.
	t.Setenv("DOCKER_HOST", "unix:///nonexistent/mcpproxy-fake-docker.sock")

	useRealDockerResolver(t)
	restore := shellwrap.SetWellKnownDockerPathsForTest(func() []string { return []string{shim} })
	t.Cleanup(restore)
	return fd
}

// fakeFixtureTSV renders the `ps` fixture the shim reads.
func fakeFixtureTSV(containers []fakeContainer) []byte {
	var tsv strings.Builder
	for _, c := range containers {
		labels := make([]string, 0, len(c.Labels))
		for k, v := range c.Labels {
			labels = append(labels, k+"="+v)
		}
		fmt.Fprintf(&tsv, "%s\t%s\t%s\t%s\t%s\n", c.ID, c.Name, c.Image, c.Status, strings.Join(labels, ","))
	}
	return []byte(tsv.String())
}

// fakeDockerIgnoreFiltersEnv makes the shim answer `ps` with EVERY fixture
// row regardless of --filter, so a test can prove the Go-side ownership
// predicate drops what the daemon did not.
const fakeDockerIgnoreFiltersEnv = "MCPPROXY_FAKE_DOCKER_IGNORE_FILTERS"

// dockerShellQuote single-quotes s for the fake-docker shim script. (Not
// named shellQuote: sandbox_linux_test.go declares that in the same package
// under the linux build tag.)
func dockerShellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// invocations returns every docker command line the shim received.
func (fd *fakeDocker) invocations(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(fd.logPath)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// mutationsOf returns the rm/stop/kill invocations that name id.
func (fd *fakeDocker) mutationsOf(t *testing.T, id string) []string {
	t.Helper()
	var hits []string
	for _, line := range fd.invocations(t) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "rm", "stop", "kill":
			if fields[len(fields)-1] == id {
				hits = append(hits, line)
			}
		}
	}
	return hits
}

// newOwnershipClient builds a client for server name with BOTH its loggers
// observed: c.logger (main.log) and c.upstreamLogger (server-<name>.log, the
// file tail_log serves).
func newOwnershipClient(name string, cfg *config.ServerConfig) (*Client, *observer.ObservedLogs, *observer.ObservedLogs) {
	mainCore, mainLogs := observer.New(zap.DebugLevel)
	upCore, upLogs := observer.New(zap.DebugLevel)
	if cfg == nil {
		cfg = &config.ServerConfig{Command: "python", Args: []string{"-m", "mcp_server"}}
	}
	cfg.Name = name
	c := &Client{
		config:           cfg,
		logger:           zap.New(mainCore),
		upstreamLogger:   zap.New(upCore).With(zap.String("server", name)),
		isolationManager: NewIsolationManager(config.DefaultDockerIsolationConfig()),
	}
	return c, mainLogs, upLogs
}

// recordsMentioning returns every observed record whose message or any field
// value contains needle.
func recordsMentioning(logs *observer.ObservedLogs, needle string) []string {
	var hits []string
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, needle) {
			hits = append(hits, entry.Message)
			continue
		}
		for k, v := range entry.ContextMap() {
			if strings.Contains(fmt.Sprint(v), needle) {
				hits = append(hits, entry.Message+" "+k+"="+fmt.Sprint(v))
				break
			}
		}
	}
	return hits
}

const (
	foreignContainerID   = "deadbeef1234"
	foreignContainerName = "mcpproxy-a-b-wxyz"
	ownContainerID       = "cafe00000001"
	ownContainerName     = "mcpproxy-a-wxyz"
	ownerLabel           = "com.mcpproxy.server"
)

// withOwnInstance returns a copy of labels with this test process's own
// com.mcpproxy.instance value merged in. Every fixture representing a
// container this server should canonically own must carry it now that
// ownsContainer requires an instance match too (FR-007 instance-scoping
// fix, codex finding): a fixture that omits it looks like a container from
// no instance at all, which is exactly as foreign as a pre-label container.
func withOwnInstance(labels map[string]string) map[string]string {
	out := map[string]string{containerInstanceLabel: getInstanceID()}
	for k, v := range labels {
		out[k] = v
	}
	return out
}

func ownAndForeignFixture() []fakeContainer {
	return []fakeContainer{
		{ID: foreignContainerID, Name: foreignContainerName, Image: "mcp/example", Status: "Up 2 minutes",
			Labels: map[string]string{"com.mcpproxy.managed": "true", ownerLabel: "a-b"}},
		{ID: ownContainerID, Name: ownContainerName, Image: "mcp/example", Status: "Exited (0) 1 minute ago",
			Labels: withOwnInstance(map[string]string{"com.mcpproxy.managed": "true", ownerLabel: "a"})},
	}
}

// assertForeignUntouched is the shared oracle: the foreign container is
// never rm/stop/kill'd and never named — by id or by name — in either of a's
// loggers (main.log AND the per-server log tail_log serves).
func assertForeignUntouched(t *testing.T, fd *fakeDocker, mainLogs, upLogs *observer.ObservedLogs) {
	t.Helper()
	assert.Empty(t, fd.mutationsOf(t, foreignContainerID), "foreign container %s was mutated", foreignContainerID)
	for _, needle := range []string{foreignContainerID, foreignContainerName} {
		assert.Empty(t, recordsMentioning(upLogs, needle), "foreign %q written into a's per-server log", needle)
		assert.Empty(t, recordsMentioning(mainLogs, needle), "foreign %q written into main log under server=a", needle)
	}
}

// FR007-G5 (connect path): ensureNoExistingContainers for server `a` with
// hidden `a-b`'s live container and a's own stale container present.
func TestDockerCleanup_MatchesOnlyCanonicalOwner_Connect(t *testing.T) {
	fd := installFakeDocker(t, ownAndForeignFixture())
	c, mainLogs, upLogs := newOwnershipClient("a", nil)

	require.NoError(t, c.ensureNoExistingContainers(context.Background()))

	assertForeignUntouched(t, fd, mainLogs, upLogs)
	assert.NotEmpty(t, fd.mutationsOf(t, ownContainerID), "a's own stale container must still be removed; invocations:\n%s",
		strings.Join(fd.invocations(t), "\n"))
	assert.NotEmpty(t, recordsMentioning(upLogs, ownContainerID), "removing a's own container is still recorded in a's log")
}

// FR007-G5 (disconnect name-pattern fallback): no known container id or
// name, so the client falls back to pattern cleanup; the foreign container
// matches the name prefix but not the canonical-owner predicate.
func TestDockerCleanup_MatchesOnlyCanonicalOwner_DisconnectNamePattern(t *testing.T) {
	fd := installFakeDocker(t, ownAndForeignFixture())
	c, mainLogs, upLogs := newOwnershipClient("a", &config.ServerConfig{
		Command: "docker", Args: []string{"run", "-i", "--rm", "mcp/example"},
	})

	c.killDockerContainerByCommandWithContext(context.Background())

	assertForeignUntouched(t, fd, mainLogs, upLogs)
	assert.NotEmpty(t, fd.mutationsOf(t, ownContainerID), "a's own container must still be stopped; invocations:\n%s",
		strings.Join(fd.invocations(t), "\n"))
}

// FR007-G5 (image-name fallback, D9): no owned container at all, empty known
// container id, and two foreign containers on the SAME image — one whose
// name matches the prefix, one that does not. The name-pattern step finds no
// owned container and the image-name fallback must touch nothing.
func TestDockerCleanup_ImageNameFallback_TouchesNothingForeign(t *testing.T) {
	const unrelatedID = "feedface0002"
	fd := installFakeDocker(t, []fakeContainer{
		{ID: foreignContainerID, Name: foreignContainerName, Image: "mcp/example", Status: "Up 2 minutes",
			Labels: map[string]string{ownerLabel: "a-b"}},
		{ID: unrelatedID, Name: "unrelated-tool", Image: "mcp/example", Status: "Up 5 minutes",
			Labels: map[string]string{}},
	})
	c, mainLogs, upLogs := newOwnershipClient("a", &config.ServerConfig{
		Command: "docker", Args: []string{"run", "-i", "--rm", "mcp/example"},
	})

	c.killDockerContainerByCommandWithContext(context.Background())

	assertForeignUntouched(t, fd, mainLogs, upLogs)
	assert.Empty(t, fd.mutationsOf(t, unrelatedID), "a container merely sharing the image was mutated")
	assert.Empty(t, recordsMentioning(upLogs, unrelatedID), "a container merely sharing the image was written into a's log")
	assert.Empty(t, recordsMentioning(mainLogs, unrelatedID))
	for _, line := range fd.invocations(t) {
		f := strings.Fields(line)
		if len(f) > 0 {
			assert.NotContains(t, []string{"rm", "stop", "kill"}, f[0], "no container may be mutated: %q", line)
		}
	}
}

// FR007-G5 unit matcher table, driven through ensureNoExistingContainers so
// it compiles against HEAD: ownership = label com.mcpproxy.server == raw
// server name AND name =~ ^mcpproxy-<sanitised>-[a-z0-9]{4}$. Rows cover
// `a` vs `a-b` vs `a/b` vs `A` (the label is the only signal that separates
// a/b from a-b — both sanitise to mcpproxy-a-b-*), pre-label containers and
// the regex guard.
func TestDockerCleanup_OwnershipMatcherTable(t *testing.T) {
	cases := []struct {
		name   string
		server string
		cname  string
		labels map[string]string
		owned  bool
	}{
		{"own label and canonical name", "a", "mcpproxy-a-wxyz", withOwnInstance(map[string]string{ownerLabel: "a"}), true},
		{"a-b container, server a", "a", "mcpproxy-a-b-wxyz", map[string]string{ownerLabel: "a-b"}, false},
		{"a/b container, server a", "a", "mcpproxy-a-b-wxyz", map[string]string{ownerLabel: "a/b"}, false},
		{"case-different label", "a", "mcpproxy-a-wxyz", map[string]string{ownerLabel: "A"}, false},
		{"case-different name and label", "a", "mcpproxy-A-wxyz", map[string]string{ownerLabel: "A"}, false},
		{"pre-label container", "a", "mcpproxy-a-wxyz", map[string]string{}, false},
		{"label mismatch, canonical name", "a", "mcpproxy-a-wxyz", map[string]string{ownerLabel: "a-b"}, false},
		{"own label, name with extra segment", "a", "mcpproxy-a-wxyz-extra", map[string]string{ownerLabel: "a"}, false},
		{"own label, uppercase suffix", "a", "mcpproxy-a-WXYZ", map[string]string{ownerLabel: "a"}, false},
		{"own label, short suffix", "a", "mcpproxy-a-wxy", map[string]string{ownerLabel: "a"}, false},
		{"server a/b owns its container", "a/b", "mcpproxy-a-b-wxyz", withOwnInstance(map[string]string{ownerLabel: "a/b"}), true},
		{"server a/b vs a-b's container", "a/b", "mcpproxy-a-b-wxyz", map[string]string{ownerLabel: "a-b"}, false},
		{"server a-b owns its container", "a-b", "mcpproxy-a-b-wxyz", withOwnInstance(map[string]string{ownerLabel: "a-b"}), true},
		{"server a-b vs a/b's container", "a-b", "mcpproxy-a-b-wxyz", map[string]string{ownerLabel: "a/b"}, false},
		{"server A vs a's container", "A", "mcpproxy-a-wxyz", map[string]string{ownerLabel: "a"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const id = "0123456789ab"
			fd := installFakeDocker(t, []fakeContainer{{ID: id, Name: tc.cname, Image: "img", Status: "Up", Labels: tc.labels}})
			c, mainLogs, upLogs := newOwnershipClient(tc.server, nil)

			require.NoError(t, c.ensureNoExistingContainers(context.Background()))

			mutated := fd.mutationsOf(t, id)
			if tc.owned {
				assert.NotEmpty(t, mutated, "owned container must be removed; invocations:\n%s", strings.Join(fd.invocations(t), "\n"))
			} else {
				assert.Empty(t, mutated, "foreign container removed by server %q", tc.server)
				assert.Empty(t, recordsMentioning(upLogs, id), "foreign container id written into %q's per-server log", tc.server)
				assert.Empty(t, recordsMentioning(upLogs, tc.cname), "foreign container name written into %q's per-server log", tc.server)
				assert.Empty(t, recordsMentioning(mainLogs, id), "foreign container id logged under server=%q", tc.server)
			}
		})
	}
}

// Critique round 1, finding C1.5: the pre-start sweep's count record is a
// container subject (internal/logs D8 rule 3 treats `container_count` like
// `container_id`), so the record written to the per-server log must carry
// `container_owner` == this server or the attributed reader withholds it
// from the server's own scoped agent.
func TestDockerCleanup_CountRecordCarriesContainerOwner(t *testing.T) {
	installFakeDocker(t, ownAndForeignFixture())
	c, _, upLogs := newOwnershipClient("a", nil)

	require.NoError(t, c.ensureNoExistingContainers(context.Background()))

	counts := upLogs.FilterMessage("Cleaning up existing containers before creating new one").All()
	require.Len(t, counts, 1)
	fields := counts[0].ContextMap()
	assert.EqualValues(t, 1, fields["container_count"], "the count is of a's own containers only")
	assert.Equal(t, "a", fields["container_owner"], "count record must carry container_owner so a's scoped reader can attribute it")

	// Codex round 3, docker finding 3: the value is the label Docker
	// reported for the counted rows (D9: never the requesting name). The
	// predicate makes the two equal byte-for-byte, so this pins provenance
	// by construction: the count record's owner must be the readback value
	// the row records carry.
	owned, err := c.listOwnedContainers(context.Background(), true)
	require.NoError(t, err)
	require.NotEmpty(t, owned)
	assert.Equal(t, owned[0].Owner, fields["container_owner"], "count record owner must be the label read back from Docker")
}

// Critique round 1, finding C2.3: ownsContainer is the Go-side half of the
// D9 belt-and-braces (docker filters server-side, Go re-checks). The table
// above drives it through the shim, which honours the same filters, so a
// predicate that returned true for everything still passed. This is the
// direct table, plus a filter-blind shim mode below.
func TestOwnsContainer_Predicate(t *testing.T) {
	own := getInstanceID()
	cases := []struct {
		name     string
		server   string
		cname    string
		label    string
		instance string
		owned    bool
	}{
		{"own label and canonical name", "a", "mcpproxy-a-wxyz", "a", own, true},
		{"docker-style leading slash is not canonical", "a", "/mcpproxy-a-wxyz", "a", own, false},
		{"a-b container, server a", "a", "mcpproxy-a-b-wxyz", "a-b", own, false},
		{"a/b container, server a", "a", "mcpproxy-a-b-wxyz", "a/b", own, false},
		{"case-different label", "a", "mcpproxy-a-wxyz", "A", own, false},
		{"pre-label container", "a", "mcpproxy-a-wxyz", "", own, false},
		{"label mismatch, canonical name", "a", "mcpproxy-a-wxyz", "a-b", own, false},
		{"own label, name with extra segment", "a", "mcpproxy-a-wxyz-extra", "a", own, false},
		{"own label, uppercase suffix", "a", "mcpproxy-a-WXYZ", "a", own, false},
		{"own label, short suffix", "a", "mcpproxy-a-wxy", "a", own, false},
		{"own label, long suffix", "a", "mcpproxy-a-wxyz1", "a", own, false},
		{"own label, wrong prefix", "a", "other-a-wxyz", "a", own, false},
		{"server a/b owns its container", "a/b", "mcpproxy-a-b-wxyz", "a/b", own, true},
		{"server a/b vs a-b's container", "a/b", "mcpproxy-a-b-wxyz", "a-b", own, false},
		{"server a-b owns its container", "a-b", "mcpproxy-a-b-wxyz", "a-b", own, true},
		{"server a-b vs a/b's container", "a-b", "mcpproxy-a-b-wxyz", "a/b", own, false},
		{"server A vs a's container", "A", "mcpproxy-a-wxyz", "a", own, false},
		// The sanitiser keeps '.', so a.b names mcpproxy-a.b-*; QuoteMeta keeps
		// the dot literal in the pattern rather than a wildcard.
		{"regex metacharacters in the name are literal", "a.b", "mcpproxy-a.b-wxyz", "a.b", own, true},
		{"regex metacharacters do not widen the match", "a.b", "mcpproxy-aXb-wxyz", "a.b", own, false},
		// FR-007 instance-scoping (codex finding, PR E): the label AND name
		// can both match exactly and it must still be rejected when the
		// container belongs to a DIFFERENT (or no) mcpproxy instance — two
		// separate processes can configure a server with the same raw name.
		{"own label and canonical name, no instance label (pre-#1300 or foreign)", "a", "mcpproxy-a-wxyz", "a", "", false},
		{"own label and canonical name, different instance", "a", "mcpproxy-a-wxyz", "a", "some-other-instance-id", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.owned, ownsContainer(tc.server, tc.cname, tc.label, tc.instance))
		})
	}
}

// Critique round 1, finding C2.3: with the shim ignoring every --filter (a
// daemon that returned rows the filters should have dropped), listOwnedContainers
// must drop them itself; the pre-start sweep then still removes only a's own
// container and never names the foreign one.
func TestDockerCleanup_GoPredicateDropsRowsTheDaemonDidNotFilter(t *testing.T) {
	fd := installFakeDocker(t, ownAndForeignFixture())
	t.Setenv(fakeDockerIgnoreFiltersEnv, "1")
	c, mainLogs, upLogs := newOwnershipClient("a", nil)

	owned, err := c.listOwnedContainers(context.Background(), true)
	require.NoError(t, err)
	require.Len(t, owned, 1, "only a's own container survives the Go-side predicate; got %+v", owned)
	assert.Equal(t, ownContainerID, owned[0].ID)

	require.NoError(t, c.ensureNoExistingContainers(context.Background()))
	assertForeignUntouched(t, fd, mainLogs, upLogs)
	assert.NotEmpty(t, fd.mutationsOf(t, ownContainerID))
}

// shortenCidfilePoll makes readContainerIDWithContext give up on the cidfile
// almost immediately (the production wait is 10 s) so the name-recovery
// fallback is reachable in a unit test.
func shortenCidfilePoll(t *testing.T) {
	t.Helper()
	attempts, interval := cidfileReadAttempts, cidfileReadInterval
	cidfileReadAttempts, cidfileReadInterval = 2, time.Millisecond
	t.Cleanup(func() { cidfileReadAttempts, cidfileReadInterval = attempts, interval })
}

// Codex round 1 (PR E), finding 2: the cidfile path. A user-configured
// direct `docker run --name custom image` upstream gets --cidfile injected
// but carries neither the com.mcpproxy.server label nor a canonical name, so
// it fails ownsContainer on both halves. The pre-fix code recorded its id as
// owned, wrote it into a's per-server log with a fabricated
// container_owner=a, and stopped/killed it on disconnect. Under D9 a
// user-`--name` container is not ours: the id captured from the cidfile
// must be inspected, and a container that fails ownership is left alone and
// never named in a's per-server log. The fixture holds the FULL id, as
// `docker ps --no-trunc` reports it (codex round 6: every read is matched
// back by the full id exactly).
func TestDockerCleanup_CidfileContainerMustPassOwnership(t *testing.T) {
	const customID = "c0ffee000001"
	const customFullID = customID + "0000000000000000000000000000000000000000000000000000"
	cases := []struct {
		name  string
		row   fakeContainer
		owned bool
	}{
		{"user --name custom, no label", fakeContainer{ID: customFullID, Name: "custom", Image: "mcp/example", Status: "Up 1 second", Labels: map[string]string{}}, false},
		{"own label, user --name custom via extra_args", fakeContainer{ID: customFullID, Name: "custom", Image: "mcp/example", Status: "Up 1 second", Labels: map[string]string{ownerLabel: "a"}}, false},
		{"foreign label, canonical-looking name", fakeContainer{ID: customFullID, Name: "mcpproxy-a-wxyz", Image: "mcp/example", Status: "Up 1 second", Labels: map[string]string{ownerLabel: "a-b"}}, false},
		{"own label and canonical name", fakeContainer{ID: customFullID, Name: "mcpproxy-a-wxyz", Image: "mcp/example", Status: "Up 1 second", Labels: withOwnInstance(map[string]string{ownerLabel: "a"})}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fd := installFakeDocker(t, []fakeContainer{tc.row})
			c, _, upLogs := newOwnershipClient("a", &config.ServerConfig{
				Command: "docker", Args: []string{"run", "-i", "--rm", "--name", "custom", "mcp/example"},
			})

			cidFile := filepath.Join(t.TempDir(), "cid")
			require.NoError(t, os.WriteFile(cidFile, []byte(customFullID+"\n"), 0o600))
			c.readContainerIDWithContext(context.Background(), cidFile)

			c.mu.Lock()
			c.killDockerContainerWithContext(context.Background())
			c.mu.Unlock()

			mutated := append(fd.mutationsOf(t, customFullID), fd.mutationsOf(t, customID)...)
			if tc.owned {
				assert.NotEmpty(t, mutated, "a's own container must still be stopped; invocations:\n%s", strings.Join(fd.invocations(t), "\n"))
				for _, entry := range upLogs.All() {
					if owner, ok := entry.ContextMap()["container_owner"]; ok {
						assert.Equal(t, "a", owner, "container_owner must be the label read back")
					}
				}
				return
			}
			assert.Empty(t, mutated, "container that fails ownership was stopped/killed: %v", mutated)
			for _, needle := range []string{customFullID, customID, tc.row.Name} {
				assert.Empty(t, recordsMentioning(upLogs, needle), "unowned %q written into a's per-server log", needle)
			}
			for _, entry := range upLogs.All() {
				_, has := entry.ContextMap()["container_owner"]
				assert.False(t, has, "container_owner fabricated on record %q", entry.Message)
			}
		})
	}
}

// Codex round 8 (PR E), finding 1: a cidfile row that fails ownership, or
// whose ownership Docker read itself fails, must not name any id in EITHER
// logger. TestDockerCleanup_CidfileContainerMustPassOwnership already covers
// upLogs (the per-server log); trackCidfileContainer's err!=nil and !ok
// branches still logged shortContainerID(containerID) into mainLogs (the
// admin-facing main.log), unlike mutateOwnedContainer's refusal branches
// which name only the server, cleanup_path and operation.
func TestDockerCleanup_CidfileRefusal_MainLogRecordsNoID(t *testing.T) {
	const customID = "c0ffee000002"
	const customFullID = customID + "0000000000000000000000000000000000000000000000000000"

	t.Run("not owned", func(t *testing.T) {
		installFakeDocker(t, []fakeContainer{
			{ID: customFullID, Name: "custom", Image: "mcp/example", Status: "Up 1 second", Labels: map[string]string{}},
		})
		c, mainLogs, _ := newOwnershipClient("a", &config.ServerConfig{
			Command: "docker", Args: []string{"run", "-i", "--rm", "--name", "custom", "mcp/example"},
		})
		cidFile := filepath.Join(t.TempDir(), "cid")
		require.NoError(t, os.WriteFile(cidFile, []byte(customFullID+"\n"), 0o600))
		c.readContainerIDWithContext(context.Background(), cidFile)

		require.NotEmpty(t, mainLogs.All(), "expected a refusal record in the main log")
		for _, entry := range mainLogs.All() {
			_, has := entry.ContextMap()["container_id"]
			assert.False(t, has, "unowned container's id recorded in main log: %q", entry.Message)
		}
	})

	t.Run("docker read failure", func(t *testing.T) {
		fd := installFakeDocker(t, []fakeContainer{
			{ID: customFullID, Name: "mcpproxy-a-wxyz", Image: "mcp/example", Status: "Up 1 second", Labels: map[string]string{ownerLabel: "a"}},
		})
		fd.failVerbs(t, "ps")
		c, mainLogs, _ := newOwnershipClient("a", &config.ServerConfig{
			Command: "docker", Args: []string{"run", "-i", "--rm", "--name", "custom", "mcp/example"},
		})
		cidFile := filepath.Join(t.TempDir(), "cid")
		require.NoError(t, os.WriteFile(cidFile, []byte(customFullID+"\n"), 0o600))
		c.readContainerIDWithContext(context.Background(), cidFile)

		require.NotEmpty(t, mainLogs.All(), "expected a refusal record in the main log")
		for _, entry := range mainLogs.All() {
			_, has := entry.ContextMap()["container_id"]
			assert.False(t, has, "docker-read-failure recorded a container id in main log: %q", entry.Message)
		}
	})
}

// Codex round 1 (PR E), finding 3: the exact-name paths (cidfile recovery
// by name and killDockerContainerByNameWithContext) filtered by label and
// the tracked name only, never applied ownsContainer, and wrote
// container_owner from the REQUESTED server rather than the label read
// back. A foreign `--label com.mcpproxy.server=a --name custom` container
// whose name is the tracked one must be neither stopped nor named in a's
// log; an owned canonical container on the same paths still is, with
// container_owner equal to its label.
func TestDockerCleanup_ExactNamePathsApplyOwnership(t *testing.T) {
	const foreignID = "f0e1d2c3b4a5"
	cases := []struct {
		name    string
		tracked string
		row     fakeContainer
		owned   bool
	}{
		{"foreign label=a --name custom", "custom",
			fakeContainer{ID: foreignID, Name: "custom", Image: "mcp/example", Status: "Up 1 second", Labels: map[string]string{ownerLabel: "a"}}, false},
		{"foreign label=a-b canonical-looking name", ownContainerName,
			fakeContainer{ID: foreignID, Name: ownContainerName, Image: "mcp/example", Status: "Up 1 second", Labels: map[string]string{ownerLabel: "a-b"}}, false},
		{"own label and canonical name", ownContainerName,
			fakeContainer{ID: ownContainerID, Name: ownContainerName, Image: "mcp/example", Status: "Up 1 second", Labels: withOwnInstance(map[string]string{ownerLabel: "a"})}, true},
	}
	for _, tc := range cases {
		t.Run("recovery/"+tc.name, func(t *testing.T) {
			fd := installFakeDocker(t, []fakeContainer{tc.row})
			c, _, upLogs := newOwnershipClient("a", nil)
			c.containerName = tc.tracked

			// A cidfile that never appears: the read times out and recovers by name.
			shortenCidfilePoll(t)
			c.readContainerIDWithContext(context.Background(), filepath.Join(t.TempDir(), "never-written"))

			if tc.owned {
				assert.Equal(t, tc.row.ID, c.containerID, "own container must be recovered by name")
				for _, entry := range upLogs.All() {
					if owner, ok := entry.ContextMap()["container_owner"]; ok {
						assert.Equal(t, "a", owner)
					}
				}
				return
			}
			assert.Empty(t, c.containerID, "foreign container recorded as owned via name recovery")
			assert.Empty(t, recordsMentioning(upLogs, tc.row.ID), "foreign id written into a's per-server log")
			assert.Empty(t, fd.mutationsOf(t, tc.row.ID))
		})
		t.Run("kill_by_name/"+tc.name, func(t *testing.T) {
			fd := installFakeDocker(t, []fakeContainer{tc.row})
			c, mainLogs, upLogs := newOwnershipClient("a", nil)

			ok := c.killDockerContainerByNameWithContext(context.Background(), tc.tracked)

			if tc.owned {
				assert.True(t, ok)
				assert.NotEmpty(t, fd.mutationsOf(t, tc.row.ID), "own container must be stopped; invocations:\n%s", strings.Join(fd.invocations(t), "\n"))
				for _, entry := range upLogs.All() {
					if owner, has := entry.ContextMap()["container_owner"]; has {
						assert.Equal(t, "a", owner, "container_owner must be the label read back")
					}
				}
				return
			}
			assert.False(t, ok)
			assert.Empty(t, fd.mutationsOf(t, tc.row.ID), "foreign container stopped/killed by exact name")
			assert.Empty(t, recordsMentioning(upLogs, tc.row.ID), "foreign id written into a's per-server log")
			assert.Empty(t, recordsMentioning(mainLogs, tc.row.ID), "foreign id written into main log under server=a")
			for _, entry := range upLogs.All() {
				_, has := entry.ContextMap()["container_owner"]
				assert.False(t, has, "container_owner fabricated on record %q", entry.Message)
			}
		})
	}
}

// Codex round 3, docker finding 1: the manager's emergency path (a client
// whose Disconnect hung) ran `docker rm -f <tracked id>` with no ownership
// check, while every other stop/kill/rm path re-establishes ownership at the
// moment of the mutation. The tracked id is re-inspected here: a container
// that is no longer canonically a's — renamed to a-b's shape, or a foreign
// container under that id — is left alone and never named in a's log; a's
// own container is removed with container_owner from the label read back.
func TestForceRemoveTrackedContainerIfOwned_AppliesOwnership(t *testing.T) {
	t.Run("tracked id now foreign", func(t *testing.T) {
		fd := installFakeDocker(t, ownAndForeignFixture())
		c, mainLogs, upLogs := newOwnershipClient("a", nil)

		owner, owned, err := c.ForceRemoveTrackedContainerIfOwned(context.Background(), foreignContainerID)
		require.NoError(t, err)
		assert.False(t, owned, "a foreign container under the tracked id must not be admitted")
		assert.Empty(t, owner, "no owner evidence for a container that was not admitted")
		assert.Empty(t, fd.mutationsOf(t, foreignContainerID), "foreign container %s was mutated", foreignContainerID)
		for _, line := range fd.invocations(t) {
			assert.False(t, strings.HasPrefix(line, "rm "), "rm invoked without ownership: %s", line)
		}
		// The per-server log (tail_log) never names it; main.log keeps the
		// short TRACKED id in the "not owned" diagnostic, as the disconnect
		// path does — that id was a's own knowledge (the fixture ids are
		// already short) — but never the name read back.
		for _, needle := range []string{foreignContainerID, foreignContainerName, shortContainerID(foreignContainerID)} {
			assert.Empty(t, recordsMentioning(upLogs, needle), "foreign %q written into a's per-server log", needle)
		}
		assert.Empty(t, recordsMentioning(mainLogs, foreignContainerName), "foreign name read back written into main log under server=a")
	})

	t.Run("tracked id owned", func(t *testing.T) {
		fd := installFakeDocker(t, ownAndForeignFixture())
		c, _, upLogs := newOwnershipClient("a", nil)

		owner, owned, err := c.ForceRemoveTrackedContainerIfOwned(context.Background(), ownContainerID)
		require.NoError(t, err)
		assert.True(t, owned)
		assert.Equal(t, "a", owner, "the owner handed back is the label read back at the mutation")
		assert.Equal(t, []string{"rm -f " + ownContainerID}, fd.mutationsOf(t, ownContainerID))
		removed := upLogs.FilterMessage("Owned container force removed").All()
		require.Len(t, removed, 1)
		assert.Equal(t, "a", removed[0].ContextMap()["container_owner"], "owner is the label read back")
	})

	t.Run("no tracked id", func(t *testing.T) {
		fd := installFakeDocker(t, ownAndForeignFixture())
		c, _, _ := newOwnershipClient("a", nil)
		owner, owned, err := c.ForceRemoveTrackedContainerIfOwned(context.Background(), "")
		require.NoError(t, err)
		assert.False(t, owned)
		assert.Empty(t, owner)
		assert.Empty(t, fd.invocations(t), "nothing to remove, docker never invoked")
	})
}

// ContainerOwnedByAny is the whole-manager sweep predicate (codex round 3,
// docker finding 2): label AND canonical name for the SAME configured server.
func TestContainerOwnedByAny_Predicate(t *testing.T) {
	own := getInstanceID()
	configured := []string{"a", "a/b"}
	cases := []struct {
		name     string
		cname    string
		label    string
		instance string
		owned    bool
	}{
		{"a's canonical container", "mcpproxy-a-wxyz", "a", own, true},
		{"a/b's canonical container", "mcpproxy-a-b-wxyz", "a/b", own, true},
		{"a-b's container: a-b not configured", "mcpproxy-a-b-wxyz", "a-b", own, false},
		{"copied managed label, no server label", "postgres", "", own, false},
		{"configured label, non-canonical name", "custom", "a", own, false},
		{"canonical name for a, label of a/b", "mcpproxy-a-wxyz", "a/b", own, false},
		{"canonical name for a, no label", "mcpproxy-a-wxyz", "", own, false},
		// FR-007 instance-scoping: a's canonical container, but from another
		// (or no) mcpproxy instance, is foreign even though a is configured.
		{"a's canonical container, different instance", "mcpproxy-a-wxyz", "a", "some-other-instance-id", false},
		{"a's canonical container, no instance label", "mcpproxy-a-wxyz", "a", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.owned, ContainerOwnedByAny(configured, tc.cname, tc.label, tc.instance))
		})
	}
	assert.False(t, ContainerOwnedByAny(nil, "mcpproxy-a-wxyz", "a", own), "no configured servers, nothing is owned")
}

// TestContainerMutatorRead_RejectsEmbeddedTabInLabel is codex round 2 (PR E),
// the HIGH finding on the instance-scoping fix: containerRowFormat's
// tab-separated `docker ps` row has no escaping for a label's own value, so
// a container an attacker creates themselves can give its Instance (or
// Owner) label a value containing a literal tab: "<this instance's real
// id>\t<garbage>". A bounded split (the original SplitN(5)) would absorb
// everything after the 4th tab into Status, leaving the Instance field
// read back as EXACTLY the real instance id — smuggling an exact match past
// ownsContainer even though the field, as Docker actually reported it, was
// never that clean value. read() now requires the row split to exactly the
// expected field count; a row with an extra, attacker-controlled tab is
// rejected outright rather than leniently parsed.
func TestContainerMutatorRead_RejectsEmbeddedTabInLabel(t *testing.T) {
	if runtime.GOOS == osWindows {
		t.Skip("unix shell shim")
	}
	own := getInstanceID()
	const id = "cafe00000001"
	// containerRowFormat is ID \t Names \t Owner \t Instance \t Status (4
	// literal tabs, 5 fields). This raw row instead carries an extra tab —
	// as if the Instance label's own value were "<own>\tX" — so it splits
	// to 6 fields, not 5.
	raw := id + "\tmcpproxy-a-wxyz\ta\t" + own + "\tX\tUp 1 second\n"
	mut := ContainerMutator{
		Docker: func(ctx context.Context, _ ...string) *exec.Cmd {
			return exec.CommandContext(ctx, "printf", "%s", raw)
		},
		Owns: func(containerName, ownerLabel, instanceLabel string) bool {
			return ownsContainer("a", containerName, ownerLabel, instanceLabel)
		},
	}
	row, ok, err := mut.Verify(context.Background(), id)
	require.NoError(t, err)
	assert.False(t, ok, "a row with an extra (attacker-controlled) tab must be rejected, not leniently parsed")
	assert.Empty(t, row.Instance, "no partial row is handed back for a rejected read")
}

// TestContainerMutatorRead_RejectsNewlineSplicedRow is codex round 4 (PR E):
// a label VALUE can contain a literal NEWLINE, not just a tab. Since every
// container's `docker ps --format` output is meant to render as exactly one
// line, an attacker's own container whose Owner label is
// "junk\n<forged-id>\tmcpproxy-a-wxyz\ta\t<real-instance>" splits Docker's
// single rendered row into two: a short, malformed first fragment (missing
// fields — the attacker's own real id/name/truncated-owner) and a second
// fragment that, on its own, looks like a complete, independently
// well-formed row for a container id, name, owner and instance entirely of
// the attacker's choosing. A parser that skips only the malformed fragment
// and keeps scanning would accept the forged second line. Every malformed
// line now poisons the WHOLE read: this proves the read fails closed (not
// found) rather than falling through to the forged fragment.
func TestContainerMutatorRead_RejectsNewlineSplicedRow(t *testing.T) {
	if runtime.GOOS == osWindows {
		t.Skip("unix shell shim")
	}
	own := getInstanceID()
	const attackerID = "beef00000002"
	const forgedID = "cafe00000001" // the id this read() call actually asks about
	// Fragment 1 (attackerID's own truncated row, 3 fields — missing
	// Instance and Status): "beef00000002\tcustom\tjunk"
	// Fragment 2 (fully forged, 5 fields, looks legitimate on its own):
	// "cafe00000001\tmcpproxy-a-wxyz\ta\t<own>\tUp 1 second"
	raw := attackerID + "\tcustom\tjunk\n" + forgedID + "\tmcpproxy-a-wxyz\ta\t" + own + "\tUp 1 second\n"
	mut := ContainerMutator{
		Docker: func(ctx context.Context, _ ...string) *exec.Cmd {
			return exec.CommandContext(ctx, "printf", "%s", raw)
		},
		Owns: func(containerName, ownerLabel, instanceLabel string) bool {
			return ownsContainer("a", containerName, ownerLabel, instanceLabel)
		},
	}
	row, ok, err := mut.Verify(context.Background(), forgedID)
	require.NoError(t, err)
	assert.False(t, ok, "a newline-spliced forged row must be rejected, even though it looks well-formed on its own")
	assert.Empty(t, row.ID, "no partial row is handed back for a rejected read")
}
