package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/stdiobridge"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/stdiobridge/target"
)

const (
	stdioDefaultWait  = 15 * time.Second
	stdioKeyEnv       = "MCPPROXY_STDIO_KEY"
	stdioKeyFileLimit = 4 << 10
	stdioMinScopedLen = 16
	// stdioFlagErrorLine is the fixed, value-free line for any flag or
	// argument error (FR-019): the rejected text may hold the credential.
	stdioFlagErrorLine = "mcpproxy stdio: invalid flags or arguments; run 'mcpproxy stdio --help'"
)

// stdioRefusedRootFlags are root flags that would write files or change the
// output format; stdout carries only JSON-RPC (FR-002).
var stdioRefusedRootFlags = []string{"log-to-file", "log-dir", "output", "json"}

// silentExitError ends the process with code; its line was already written
// through the stdio command's bounded stderr sink, so executeRoot prints
// nothing (FR-015).
type silentExitError struct{ code int }

func (e *silentExitError) Error() string { return fmt.Sprintf("exit %d", e.code) }

type stdioFlags struct {
	server, profile, routing, url string
	key, keyFile                  string
	wait                          time.Duration
	tcpFallback                   bool
}

// GetStdioCommand returns `mcpproxy stdio` (Spec 141).
func GetStdioCommand() *cobra.Command {
	var f stdioFlags
	cmd := &cobra.Command{
		Use:   "stdio",
		Short: "Bridge an MCP client's stdin/stdout to the running MCPProxy core",
		Long: `Bridge an MCP client's stdin/stdout to the running MCPProxy core.

Use it as the command of a stdio-only MCP client (e.g. Claude Desktop):
  {"command": "mcpproxy", "args": ["stdio"]}

By default it connects over MCPProxy's Unix socket / named pipe. Over the
socket no key is needed and the session is the administrator; give an agent
token or client credential (--key-file) to limit what the client sees.

Exit codes: 0 stdin closed or SIGINT/SIGTERM; 1 core unreachable, refused or
lost; 4 invalid flags or credential; 130/143 second SIGINT/SIGTERM.`,
		Args:          stdioNoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runStdio(cmd, f)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.server, "server", "", "Connect to one upstream server: /mcp/s/<name>")
	fl.StringVar(&f.profile, "profile", "", "Connect to a profile: /mcp/p/<slug>")
	fl.StringVar(&f.routing, "routing", "", "Connect to a routing mode: all | code | call (/mcp/<mode>)")
	fl.StringVar(&f.url, "url", "", "Explicit MCP URL over TCP (http:// or https://); excludes --server/--profile/--routing")
	fl.StringVar(&f.key, "key", "", "Credential: agent token (mcp_agt_…), client credential (mcp_cli_…), or with --url an API key")
	fl.StringVar(&f.keyFile, "key-file", "", "Read the credential from a file (~ is expanded)")
	fl.DurationVar(&f.wait, "wait", stdioDefaultWait, "How long to wait for a core (0 = one sweep of the candidates)")
	fl.BoolVar(&f.tcpFallback, "tcp-fallback", false, "Also try the config's loopback listen address (unauthenticated; only with enable_socket:false or the packaged service; carries no credential)")

	cmd.SetFlagErrorFunc(func(c *cobra.Command, _ error) error {
		defer installStdioSignals(func() {})() // a signal during the drain takes the orderly path
		return stdioFail(stdioEarlySink(c), stdiobridge.ExitError{Code: ExitCodeConfigError, Line: stdioFlagErrorLine})
	})
	defaultHelp := cmd.HelpFunc()
	cmd.SetHelpFunc(func(c *cobra.Command, args []string) {
		// Hide the refused root flags from this command's help only.
		var restore []func()
		for _, name := range stdioRefusedRootFlags {
			if fl := c.InheritedFlags().Lookup(name); fl != nil && !fl.Hidden {
				fl.Hidden = true
				restore = append(restore, func() { fl.Hidden = false })
			}
		}
		defaultHelp(c, args)
		for _, r := range restore {
			r()
		}
	})
	return cmd
}

func stdioNoArgs(c *cobra.Command, args []string) error {
	if len(args) > 0 {
		defer installStdioSignals(func() {})() // a signal during the drain takes the orderly path
		return stdioFail(stdioEarlySink(c), stdiobridge.ExitError{Code: ExitCodeConfigError, Line: stdioFlagErrorLine})
	}
	return nil
}

// stdioFail writes the final line through the sink and returns the silent
// exit error.
func stdioFail(sink *stdioSink, e stdiobridge.ExitError) error {
	return stdioFailWithin(sink, e, time.Second)
}

// stdioFailWithin is stdioFail with the stderr drain bounded by budget.
func stdioFailWithin(sink *stdioSink, e stdiobridge.ExitError, budget time.Duration) error {
	sink.final("Error: " + e.Line)
	sink.Close(budget)
	return &silentExitError{code: e.Code}
}

// stdioLegacyConfigPath returns the legacy config serve would fall back to.
func stdioLegacyConfigPath() string {
	if _, err := os.Stat(config.ConfigFileName); err == nil {
		if abs, err := filepath.Abs(config.ConfigFileName); err == nil {
			return abs
		}
		return config.ConfigFileName
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, config.DefaultDataDir, config.ConfigFileName)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// argsNameStdio reports whether any argument before "--" is the word
// "stdio". It is consulted only when Cobra could not select a subcommand
// (the failing command is the root), so a root flag that swallowed the word
// or its own value cannot make the root print a diagnostic that echoes the
// rejected text.
// stdioSelected reports whether Cobra would select the stdio subcommand
// for args: a "stdio" that is the value of a known root flag does not
// count. An unknown flag is taken to have no value (the conservative side:
// its following "stdio" still counts).
func stdioSelected(root *cobra.Command, args []string) bool {
	if !argsNameStdio(args) {
		return false
	}
	c, _, err := root.Find(args)
	if err == nil && c != nil && c.Name() == "stdio" && c.Parent() == root {
		return true
	}
	if err != nil || c == nil || c == root {
		// Cobra selected no subcommand: its own scan may have taken another
		// flag (e.g. "--key") as an unknown flag's value and will report the
		// next word, possibly the credential, as an unknown command. Every
		// "stdio" that is not the value of a known root flag counts.
		for i, a := range args {
			if argTerminates(args, i) {
				break
			}
			if a == "stdio" && (i == 0 || !rootFlagTakesValue(root, args[i-1])) {
				return true
			}
		}
		return false
	}
	// Cobra takes the argument after an unknown "--flag" as its value; the
	// rejected text may then hold the credential, so a "stdio" right after
	// an unknown flag keeps the stdio handling.
	for i := 1; i < len(args); i++ {
		if argTerminates(args, i-1) {
			break
		}
		if args[i] != "stdio" {
			continue
		}
		prev := args[i-1]
		if !strings.HasPrefix(prev, "-") || prev == "-" || strings.Contains(prev, "=") {
			continue
		}
		name := strings.TrimLeft(prev, "-")
		// Known on the root, or on the command Cobra selected (e.g. serve's
		// --listen takes "stdio" as its value).
		sets := []*pflag.FlagSet{root.Flags(), root.PersistentFlags()}
		if c, _, err := root.Find(args); err == nil && c != nil && c != root {
			sets = append(sets, c.Flags(), c.InheritedFlags())
		}
		known := false
		for _, fs := range sets {
			if strings.HasPrefix(prev, "--") {
				known = known || fs.Lookup(name) != nil
			} else {
				known = known || fs.ShorthandLookup(name[len(name)-1:]) != nil
			}
		}
		if !known {
			return true
		}
	}
	return false
}

// rootFlagTakesValue reports whether arg is a known root flag, written
// without "=", that takes the next argument as its value.
func rootFlagTakesValue(root *cobra.Command, arg string) bool {
	if !strings.HasPrefix(arg, "-") || arg == "-" || arg == "--" || strings.Contains(arg, "=") {
		return false
	}
	name := strings.TrimLeft(arg, "-")
	for _, fs := range []*pflag.FlagSet{root.Flags(), root.PersistentFlags()} {
		var f *pflag.Flag
		if strings.HasPrefix(arg, "--") {
			f = fs.Lookup(name)
		} else if name != "" {
			f = fs.ShorthandLookup(name[len(name)-1:])
		}
		if f != nil && f.NoOptDefVal == "" {
			return true
		}
	}
	return false
}

// argTerminates reports whether args[i] is a "--" that ends the flags: one
// right after a flag without "=" may be that flag's value (pflag takes it),
// so it does not count (the conservative side keeps the stdio handling).
func argTerminates(args []string, i int) bool {
	if args[i] != "--" {
		return false
	}
	if i > 0 {
		prev := args[i-1]
		if strings.HasPrefix(prev, "-") && prev != "-" && prev != "--" && !strings.Contains(prev, "=") {
			return false
		}
	}
	return true
}

func argsNameStdio(args []string) bool {
	for i, a := range args {
		if argTerminates(args, i) {
			return false
		}
		if a == "stdio" {
			return true
		}
	}
	return false
}

// stdioRawArgs returns the process arguments (a variable for tests).
var stdioRawArgs = func() []string { return rootArgs(nil) }

// stdioEarlySink is the sink of a failure before the credential was
// resolved: it withholds every value that may be the credential — each
// --key value in the arguments (also one a failed parse left unused), the
// parsed --key and MCPPROXY_STDIO_KEY (FR-005).
func stdioEarlySink(cmd *cobra.Command, extra ...string) *stdioSink {
	creds := append([]string(nil), extra...)
	args := stdioRawArgs()
	// Every argument is scanned, also after a "--" (which may itself have
	// been taken as a flag's value): over-withholding is harmless.
	for i, a := range args {
		switch {
		case strings.HasPrefix(a, "--key="):
			creds = append(creds, strings.TrimPrefix(a, "--key="))
		case a == "--key" && i+1 < len(args):
			creds = append(creds, args[i+1])
		}
	}
	if cmd != nil {
		if fl := cmd.Flags().Lookup("key"); fl != nil {
			creds = append(creds, fl.Value.String())
		}
	}
	if v, ok := os.LookupEnv(stdioKeyEnv); ok {
		creds = append(creds, v, strings.TrimSpace(v))
	}
	return newStdioSink(creds...)
}

// stdioRootError writes the fixed flag-error line for an error the root
// command produced on a stdio invocation and returns its exit code.
func stdioRootError() int {
	defer installStdioSignals(func() {})() // a signal during the drain takes the orderly path
	_ = stdioFail(stdioEarlySink(nil), stdiobridge.ExitError{Code: ExitCodeConfigError, Line: stdioFlagErrorLine})
	return ExitCodeConfigError
}

func runStdio(cmd *cobra.Command, f stdioFlags) error {
	// Signals are handled from the start, so a signal during a startup
	// failure's bounded stderr drain still takes the orderly path.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopSignals := installStdioSignals(cancel)
	defer stopSignals()
	// The standard logger writes to stderr directly (net/http logs bytes an
	// idle connection received, verbatim): every stderr line goes through
	// the bounded, redacting sink instead (FR-005, FR-015).
	log.SetOutput(io.Discard)

	for _, name := range stdioRefusedRootFlags {
		if fl := cmd.Flags().Lookup(name); fl != nil && fl.Changed {
			return stdioFail(stdioEarlySink(cmd), stdiobridge.ExitError{Code: ExitCodeConfigError, Line: stdioFlagErrorLine})
		}
	}
	for _, name := range []string{"server", "profile", "routing", "key-file"} {
		if fl := cmd.Flags().Lookup(name); fl != nil && fl.Changed && strings.TrimSpace(fl.Value.String()) == "" {
			return stdioFail(stdioEarlySink(cmd), stdiobridge.ExitError{Code: ExitCodeConfigError, Line: "mcpproxy stdio: --" + name + " is empty"})
		}
	}
	// A string value that starts with "-" is a flag the parser took as the
	// previous flag's missing value (e.g. "--config --key=…"): refused with
	// the fixed line, so the swallowed text (maybe the credential) is never
	// echoed as a path or name.
	// Every value given counts, not only the last of a repeated flag.
	if stdioFlagSwallowed.Load() {
		return stdioFail(stdioEarlySink(cmd), stdiobridge.ExitError{Code: ExitCodeConfigError, Line: stdioFlagErrorLine})
	}
	if f.wait < 0 {
		return stdioFail(stdioEarlySink(cmd), stdiobridge.ExitError{Code: ExitCodeConfigError, Line: stdioFlagErrorLine})
	}
	// An invalid --log-level is an error, never ignored: a missing value
	// would otherwise swallow the next argument (such as --key=…).
	level, ok := stdioLogLevel(logLevel)
	if !ok {
		return stdioFail(stdioEarlySink(cmd), stdiobridge.ExitError{Code: ExitCodeConfigError, Line: stdioFlagErrorLine})
	}

	keySet := cmd.Flags().Changed("key")
	keyFileSet := cmd.Flags().Changed("key-file")
	// Startup file reads (the key file, the config) may block on a stalled
	// filesystem: a signal still ends the command within the bound.
	cred, stopped, err := beforeStop(ctx, func() (string, error) {
		return resolveStdioCredential(f.key, keySet, f.keyFile, keyFileSet, os.LookupEnv)
	})
	if stopped {
		return nil
	}
	if err != nil {
		var rej *credentialRejectedError
		rejected := ""
		if errors.As(err, &rej) {
			rejected = rej.cred
		}
		// Every value that may be the credential is withheld, also when the
		// error is about the sources (e.g. --key with --key-file).
		return stdioFail(stdioEarlySink(cmd, rejected), stdiobridge.ExitError{Code: ExitCodeConfigError, Line: err.Error()})
	}
	sink := newStdioSink(cred)

	path, err := stdioPath(f)
	if err != nil {
		return stdioFail(sink, stdiobridge.ExitError{Code: ExitCodeConfigError, Line: err.Error()})
	}

	in := target.Input{
		URL:           f.url,
		URLFlag:       cmd.Flags().Changed("url"),
		ConfigPath:    configFile,
		ConfigFlag:    cmd.Flags().Changed("config"),
		DataDir:       dataDir,
		DataDirFlag:   cmd.Flags().Changed("data-dir"),
		Path:          path,
		TCPFallback:   f.tcpFallback,
		HasCredential: cred != "",
		LegacyConfig:  stdioLegacyConfigPath,
	}
	// An exclusive target (--url, an http(s) MCPPROXY_TRAY_ENDPOINT) is
	// selected first and skips the packaged-path resolution.
	env := os.Getenv("MCPPROXY_TRAY_ENDPOINT") // as the resolver reads it
	exclusive := in.URLFlag || target.IsHTTPEndpoint(env)
	if systemMode && !exclusive {
		if packagedPaths.GOOS != "linux" {
			return stdioFail(sink, stdiobridge.ExitError{Code: ExitCodeConfigError, Line: "mcpproxy stdio: --system is only available on Linux"})
		}
		if in.ConfigFlag || in.DataDirFlag {
			return stdioFail(sink, stdiobridge.ExitError{Code: ExitCodeConfigError, Line: "mcpproxy stdio: --system cannot be combined with --config or --data-dir"})
		}
		in.System, in.SystemConfig, in.SystemDataDir = true, packagedPaths.ConfigPath, packagedPaths.DataDir
	}
	tg, stopped, err := beforeStop(ctx, func() (*target.Target, error) {
		// The packaged-path check and the home and working directory
		// lookups may block too; an exclusive target needs none of them.
		in.PackagedService = !exclusive && (systemMode || packagedPaths.detected())
		if !exclusive {
			in.Home, _ = os.UserHomeDir()
			in.Cwd, _ = os.Getwd()
		}
		return target.Resolve(in)
	})
	if stopped {
		sink.Close(time.Second)
		return nil
	}
	if err != nil {
		return stdioFail(sink, stdiobridge.ExitError{Code: ExitCodeConfigError, Line: stdioConfigErrorLine(err, in.System)})
	}
	userAgent := "mcpproxy-stdio/" + version
	if err := checkStdioTargetCredential(tg, cred, userAgent); err != nil {
		return stdioFail(sink, stdiobridge.ExitError{Code: ExitCodeConfigError, Line: err.Error()})
	}
	for _, w := range tg.Warnings {
		sink.Line(w)
	}

	logger := zap.New(zapcore.NewCore(
		zapcore.NewConsoleEncoder(zap.NewDevelopmentEncoderConfig()),
		zapcore.AddSync(sink), level))

	candidates := tg.Candidates
	b := stdiobridge.New(stdiobridge.Options{
		Candidates:       func() []stdiobridge.Candidate { return candidates },
		Credential:       cred,
		Wait:             f.wait,
		Version:          version,
		Logger:           logger,
		Diag:             sink.Line,
		ProtocolVersions: mcp.LegacyProtocolVersions(),
		NotRunningHint:   tg.NotRunningHint,
	})
	err = b.Run(ctx, os.Stdin, os.Stdout)
	// The stderr drain shares the shutdown's 5 s bound (FR-015).
	budget := b.ExitBudget(time.Second)
	var ee *stdiobridge.ExitError
	if errors.As(err, &ee) {
		return stdioFailWithin(sink, *ee, budget)
	}
	sink.Close(budget)
	return nil
}

// stdioSystemHint is the static, argv-free recovery hint for the packaged
// service (plan step 4): its config and socket belong to the service user.
const stdioSystemHint = "the packaged service's files belong to its user: run the bridge as that user (sudo -u mcpproxy mcpproxy --system stdio) or use --url"

// stdioConfigErrorLine is the exit line of a target resolution failure; with
// --system it carries the packaged-service hint.
func stdioConfigErrorLine(err error, system bool) string {
	line := "mcpproxy stdio: " + err.Error()
	if system {
		line += "; " + stdioSystemHint
	}
	return line
}

// stdioPath maps the endpoint selectors to the MCP path (FR-006).
func stdioPath(f stdioFlags) (string, error) {
	n := 0
	for _, s := range []string{f.server, f.profile, f.routing} {
		if s != "" {
			n++
		}
	}
	switch {
	case n > 1:
		return "", errors.New("mcpproxy stdio: give at most one of --server, --profile, --routing")
	case n > 0 && f.url != "":
		return "", errors.New("mcpproxy stdio: --url already names the path; drop --server/--profile/--routing")
	case f.server != "":
		if strings.Contains(f.server, "/") {
			return "", errors.New("mcpproxy stdio: --server names containing '/' are not supported yet; use --url")
		}
		return "/mcp/s/" + url.PathEscape(f.server), nil
	case f.profile != "":
		return "/mcp/p/" + url.PathEscape(f.profile), nil
	case f.routing != "":
		switch f.routing {
		case "all", "code", "call":
			return "/mcp/" + f.routing, nil
		}
		return "", errors.New("mcpproxy stdio: --routing must be all, code or call")
	}
	return "/mcp", nil
}

// resolveStdioCredential applies FR-004's source rules and shape checks that
// do not depend on the target.
func resolveStdioCredential(key string, keySet bool, keyFile string, keyFileSet bool, lookupEnv func(string) (string, bool)) (string, error) {
	var cred string
	switch {
	case keySet && keyFileSet:
		return "", errors.New("mcpproxy stdio: give --key or --key-file, not both")
	case keySet:
		cred = key
	case keyFileSet:
		p := keyFile
		if target.HomeRelative(p) {
			home, err := os.UserHomeDir()
			if err != nil || !filepath.IsAbs(home) {
				// Never fall back to a literal "~" or a relative home under
				// the working directory.
				return "", errors.New("mcpproxy stdio: --key-file starts with ~ but the home directory is unknown")
			}
			if p == "~" {
				p = home
			} else {
				// Not cleaned: ".." is resolved by the OS after symlinks.
				p = target.TrimSeparators(home) + string(filepath.Separator) + p[2:]
			}
		}
		data, found, err := target.ReadBounded(p, stdioKeyFileLimit)
		if err != nil || !found {
			return "", errors.New("mcpproxy stdio: the --key-file cannot be read (it must be a regular file of at most 4 KiB)")
		}
		cred = strings.TrimSpace(string(data))
	default:
		v, ok := lookupEnv(stdioKeyEnv)
		if !ok {
			return "", nil
		}
		cred = v // only a key file is trimmed (FR-004)
	}
	if cred == "" {
		return "", credentialRejection(cred, "mcpproxy stdio: the credential is empty")
	}
	if strings.HasPrefix(cred, "mcp_oat_") {
		return "", credentialRejection(cred, "mcpproxy stdio: browser-login tokens (mcp_oat_) work only on /mcp/oauth; use an agent token or client credential")
	}
	for _, r := range cred {
		if r < 0x21 || r > 0x7e || r == '"' || r == '\\' {
			return "", credentialRejection(cred, "mcpproxy stdio: the credential must be printable ASCII without spaces, quotes or backslashes")
		}
	}
	if strings.Trim(cred, "0123456789") == "" {
		return "", credentialRejection(cred, "mcpproxy stdio: a credential made only of digits is not supported")
	}
	if strings.Contains(cred, "mcpproxy-stdio-") || inGeneratedID(cred) {
		return "", credentialRejection(cred, "mcpproxy stdio: the credential collides with the bridge's own ids")
	}
	for _, fixed := range stdioFixedTexts() {
		if strings.Contains(fixed, cred) {
			return "", credentialRejection(cred, "mcpproxy stdio: the credential occurs in the bridge's fixed protocol text; use a longer credential")
		}
	}
	return cred, nil
}

// credentialRejection builds a startup rejection that never prints the
// credential (FR-005): a message that would contain it is replaced.
func credentialRejection(cred, msg string) error {
	return &credentialRejectedError{cred: cred, msg: msg}
}

// credentialRejectedError carries the rejected credential so the line that
// reports it goes through a sink that withholds it (FR-005).
type credentialRejectedError struct {
	cred, msg string
}

func (e *credentialRejectedError) Error() string {
	if e.cred != "" && strings.Contains(e.msg, e.cred) {
		return "mcpproxy stdio: the credential was rejected"
	}
	return e.msg
}

// stdioLogLevel maps --log-level to a zap level; ok is false for a value
// that is not a level.
func stdioLogLevel(v string) (zapcore.Level, bool) {
	switch strings.ToLower(v) {
	case "":
		return zapcore.WarnLevel, true
	case "trace":
		return zapcore.DebugLevel, true // zap has no trace level
	}
	l, err := zapcore.ParseLevel(strings.ToLower(v))
	if err != nil {
		return 0, false
	}
	return l, true
}

func stdioFixedTexts() []string {
	texts := stdiobridge.FixedTexts()
	texts = append(texts, mcp.LegacyProtocolVersions()...)
	texts = append(texts, stdioFlagErrorLine, "mcpproxy-stdio/"+version)
	return texts
}

var generatedIDTemplates = []string{"mcpproxy-stdio-s#-#", "mcpproxy-stdio-p#-#", "mcpproxy-stdio-replay-#"}

var digitRun = regexp.MustCompile(`[0-9]+`)

// inGeneratedID reports whether cred is a substring of some generated id or
// token (FR-001): digit runs match any number in the templates.
func inGeneratedID(cred string) bool {
	if strings.Contains(cred, "#") {
		return false // "#" is a placeholder in the templates; no generated id contains it
	}
	pat := digitRun.ReplaceAllString(cred, "#")
	for _, t := range generatedIDTemplates {
		if strings.Contains(t, pat) {
			return true
		}
	}
	return false
}

// checkStdioTargetCredential applies the checks that depend on the target
// (FR-004, FR-005, FR-005a, FR-005b). Messages never echo a URL or the key.
func checkStdioTargetCredential(tg *target.Target, cred, userAgent string) error {
	if cred == "" {
		return nil
	}
	if !tg.Exclusive {
		if !stdiobridge.IsScopedCredential(cred) {
			return errors.New("mcpproxy stdio: give an agent token or client credential, or no key: the local MCPProxy already grants administrator access")
		}
		if len(cred) < stdioMinScopedLen {
			return errors.New("mcpproxy stdio: the credential is too short for an agent token or client credential")
		}
	}
	if target.URLContains(tg.RawExplicit, cred) {
		return errors.New("mcpproxy stdio: the target URL or endpoint contains the credential")
	}
	if strings.Contains(userAgent, cred) {
		return errors.New("mcpproxy stdio: the credential occurs in the bridge's fixed protocol text")
	}
	for _, c := range tg.Candidates {
		if target.URLContains(c.URL, cred) || target.URLContains(c.IPC, cred) {
			return errors.New("mcpproxy stdio: the target URL or endpoint contains the credential")
		}
		if c.Kind == stdiobridge.KindExplicit {
			u, err := url.Parse(c.URL)
			if err == nil && strings.Contains(u.Host, cred) {
				return errors.New("mcpproxy stdio: the target URL or endpoint contains the credential")
			}
			if err == nil && u.Scheme == "http" && !target.IsLoopbackURL(c.URL) {
				return errors.New("mcpproxy stdio: a credential is sent over plain http only to a loopback address; use https")
			}
		}
	}
	return nil
}

// installStdioSignals cancels the bridge on the first SIGINT/SIGTERM and
// exits at once on the second (FR-015).
// stdioFlagSwallowed records that a text flag of the stdio command (its
// own or the root's) was given a value starting with "-" (FR-019).
var stdioFlagSwallowed atomic.Bool

// watchedFlagValue records every value set on a text flag, so a value that
// a repeated flag later replaced is still seen.
type watchedFlagValue struct {
	pflag.Value
}

func (w watchedFlagValue) Set(v string) error {
	if strings.HasPrefix(v, "-") {
		stdioFlagSwallowed.Store(true)
	}
	return w.Value.Set(v)
}

// watchStdioFlagValues wraps the text flags the stdio command parses.
func watchStdioFlagValues(root *cobra.Command) {
	stdioFlagSwallowed.Store(false)
	wrap := func(fs *pflag.FlagSet) {
		fs.VisitAll(func(fl *pflag.Flag) {
			if t := fl.Value.Type(); t != "bool" && !numericFlag(t) {
				if _, done := fl.Value.(watchedFlagValue); !done {
					fl.Value = watchedFlagValue{fl.Value}
				}
			}
		})
	}
	wrap(root.PersistentFlags())
	for _, c := range root.Commands() {
		if c.Name() == "stdio" {
			wrap(c.Flags())
		}
	}
}

func numericFlag(typ string) bool {
	switch typ {
	case "int", "int64", "int32", "uint", "uint64", "float64", "duration":
		return true
	}
	return false
}

// beforeStop runs fn, returning early (stopped) when ctx ends first; fn's
// goroutine is left to finish on its own.
func beforeStop[T any](ctx context.Context, fn func() (T, error)) (T, bool, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := fn()
		ch <- result{v, err}
	}()
	select {
	case r := <-ch:
		if ctx.Err() != nil {
			// Both were ready: the first signal wins, so a result that
			// arrived with it never turns the clean stop into an error.
			var zero T
			return zero, true, nil
		}
		return r.v, false, r.err
	case <-ctx.Done():
		var zero T
		return zero, true, nil
	}
}

func installStdioSignals(cancel context.CancelFunc) func() {
	ignoreSIGPIPE()
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		first := true
		for {
			select {
			case <-done:
				return
			case s := <-ch:
				if first {
					first = false
					cancel()
					continue
				}
				if s == syscall.SIGTERM {
					os.Exit(143)
				}
				os.Exit(130)
			}
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}

// stdioSink is the bounded, non-blocking stderr writer of the stdio command
// (FR-015): a blocked stderr never stops the bridge; when 256 KiB are
// pending new lines are dropped and counted. Every line is checked for the
// credential last (FR-005).
type stdioSink struct {
	creds []string // withheld from every line
	out   io.Writer

	mu      sync.Mutex
	lines   []string
	size    int
	dropped int
	wake    chan struct{}
	closed  bool
	done    chan struct{}
}

const stdioSinkLimit = 256 << 10

var stdioSinkOut io.Writer = os.Stderr

func newStdioSink(creds ...string) *stdioSink {
	// A closed stderr must surface as a write error, not kill the process
	// with SIGPIPE before the exit code is returned (FR-015).
	ignoreSIGPIPE()
	s := &stdioSink{creds: stdioSinkCreds(creds), out: stdioSinkOut, wake: make(chan struct{}, 1), done: make(chan struct{})}
	go s.run()
	return s
}

// stdioSinkCreds lists what the sink withholds. Lines are written with a
// newline after each, so a credential containing CR or LF could appear
// across that newline or across two lines: each of its line segments is
// withheld on its own (conservative), and so is its escaped form. Lines
// are written escaped (EscapeControl), so other controls cannot occur raw.
func stdioSinkCreds(creds []string) []string {
	var keep []string
	for _, c := range creds {
		if c == "" {
			continue
		}
		keep = append(keep, c)
		if strings.ContainsAny(c, "\r\n") {
			keep = append(keep, stdiobridge.EscapeControl(c))
			keep = append(keep, strings.FieldsFunc(c, func(r rune) bool { return r == '\r' || r == '\n' })...)
		}
	}
	return keep
}

// stdioSinkFinalReserve is kept beyond the queue limit for the line that
// says why the command exits, so earlier logs cannot crowd it out.
const stdioSinkFinalReserve = 4 << 10

// stdioSinkFinalLineMax bounds the exit reason so it fits the reserve with
// a drop marker beside it.
const stdioSinkFinalLineMax = 2 << 10

// hasCred reports whether text, as written (with its newline), contains a
// credential the sink withholds.
func (s *stdioSink) hasCred(text string) bool {
	text += "\n"
	for _, c := range s.creds {
		if strings.Contains(text, c) {
			return true
		}
	}
	return false
}

// redact replaces every withheld string in line, longest first.
func (s *stdioSink) redact(line string) string {
	creds := append([]string(nil), s.creds...)
	sort.Slice(creds, func(i, j int) bool { return len(creds[i]) > len(creds[j]) })
	for _, c := range creds {
		if c != "" {
			line = strings.ReplaceAll(line, c, "<withheld>")
		}
	}
	return line
}

// Line queues one line.
func (s *stdioSink) Line(line string) { s.queue(line, 0) }

// final queues the exit reason, using the reserve.
func (s *stdioSink) final(line string) { s.queue(line, stdioSinkFinalReserve) }

func (s *stdioSink) queue(line string, reserve int) {
	line = strings.TrimRight(line, "\n")
	line = stdiobridge.EscapeControl(line) // no raw CR, LF or terminal control reaches stderr (FR-005)
	if s.hasCred(line) {
		// The credential is cut out and the rest of the line kept (FR-005).
		line = s.redact(line)
	}
	if s.hasCred(line) {
		// Still there (e.g. rebuilt by the cut): the first replacement that
		// does not itself contain the credential; none at all (a very short
		// credential) writes nothing.
		line = ""
		for _, alt := range []string{
			"mcpproxy stdio: a message was withheld because it contained the credential",
			"Error: mcpproxy stdio: the credential was rejected",
			"mcpproxy stdio: withheld",
		} {
			if !s.hasCred(alt) {
				line = alt
				break
			}
		}
		if line == "" {
			return // nothing safe to write
		}
	}
	if reserve > 0 && len(line) > stdioSinkFinalLineMax {
		// The exit reason always fits its reserve: the middle is cut (after
		// the credential check, so no part of a credential is exposed) on
		// rune boundaries, keeping the start and the end, where the
		// recovery advice is (e.g. a long path followed by "pass --config").
		half := stdioSinkFinalLineMax/2 - 2
		head := half
		for head > 0 && !utf8.RuneStart(line[head]) {
			head--
		}
		tail := len(line) - half
		for tail < len(line) && !utf8.RuneStart(line[tail]) {
			tail++
		}
		cutLine := line[:head] + "…" + line[tail:]
		if s.hasCred(cutLine) {
			cutLine = line[:head]
		}
		line = cutLine
	}
	s.mu.Lock()
	if s.closed || s.size+len(line)+1 > stdioSinkLimit+reserve {
		s.dropped++
		s.mu.Unlock()
		// Wake the writer: an idle one writes the drop notice now.
		select {
		case s.wake <- struct{}{}:
		default:
		}
		return
	}
	if s.dropped > 0 {
		// Room again: the drop count goes out before the next line.
		marker := fmt.Sprintf("mcpproxy stdio: %d lines dropped", s.dropped)
		if s.size+len(marker)+len(line)+2 <= stdioSinkLimit+reserve {
			s.dropped = 0
			if !s.hasCred(marker) {
				s.lines = append(s.lines, marker)
				s.size += len(marker) + 1
			}
		}
	}
	s.lines = append(s.lines, line)
	s.size += len(line) + 1
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Write lets zap log through the sink, one line per entry.
func (s *stdioSink) Write(p []byte) (int, error) {
	for _, l := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		s.Line(l)
	}
	return len(p), nil
}

func (s *stdioSink) run() {
	defer close(s.done)
	for {
		s.mu.Lock()
		if len(s.lines) == 0 && s.dropped > 0 {
			marker := fmt.Sprintf("mcpproxy stdio: %d lines dropped", s.dropped)
			s.dropped = 0
			if !s.hasCred(marker) {
				s.lines = append(s.lines, marker)
				s.size += len(marker) + 1
			}
		}
		if len(s.lines) == 0 {
			if s.closed {
				// Also when a withheld drop notice left nothing to write.
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			<-s.wake
			continue
		}
		line := s.lines[0]
		s.lines[0] = "" // the consumed slot keeps nothing alive
		s.lines = s.lines[1:]
		s.size -= len(line) + 1
		s.mu.Unlock()
		_, _ = io.WriteString(s.out, line+"\n")
	}
}

// Close lets pending lines be written for at most timeout.
func (s *stdioSink) Close(timeout time.Duration) {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	select {
	case <-s.done:
	case <-time.After(timeout):
	}
}

// rootArgs returns the process arguments the root command parsed.
func rootArgs(*cobra.Command) []string { return rootArgsFn() }

// rootArgsFn returns the process arguments (a variable for tests).
var rootArgsFn = func() []string {
	if len(os.Args) < 2 {
		return nil
	}
	return os.Args[1:]
}
