package logs

import (
	"bufio"
	"fmt"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"
)

// Log level constants
const (
	LogLevelTrace = "trace"
	LogLevelDebug = "debug"
	LogLevelInfo  = "info"
	LogLevelWarn  = "warn"
	LogLevelError = "error"
)

// DefaultLogConfig returns default logging configuration
func DefaultLogConfig() *config.LogConfig {
	return &config.LogConfig{
		Level:         LogLevelInfo,
		EnableFile:    false, // Changed: Console by default, not file
		EnableConsole: true,
		Filename:      "main.log",
		MaxSize:       10, // 10MB
		MaxBackups:    5,  // 5 backup files
		MaxAge:        30, // 30 days
		Compress:      true,
		JSONFormat:    false, // Use console format for readability
	}
}

// SetupLogger creates a logger with file and console outputs based on configuration
func SetupLogger(config *config.LogConfig) (*zap.Logger, error) {
	if config == nil {
		config = DefaultLogConfig()
	}

	// Parse log level
	var level zapcore.Level
	switch config.Level {
	case LogLevelTrace:
		level = zap.DebugLevel // Map trace to debug level for maximum verbosity
	case LogLevelDebug:
		level = zap.DebugLevel
	case LogLevelInfo:
		level = zap.InfoLevel
	case LogLevelWarn:
		level = zap.WarnLevel
	case LogLevelError:
		level = zap.ErrorLevel
	default:
		level = zap.InfoLevel
	}

	var cores []zapcore.Core

	// Console output
	if config.EnableConsole {
		consoleEncoder := getConsoleEncoder()
		consoleCore := zapcore.NewCore(
			consoleEncoder,
			zapcore.AddSync(os.Stderr),
			level,
		)
		cores = append(cores, consoleCore)
	}

	// File output
	if config.EnableFile {
		fileCore, err := createFileCore(config, level)
		if err != nil {
			return nil, fmt.Errorf("failed to create file core: %w", err)
		}
		cores = append(cores, fileCore)
	}

	if len(cores) == 0 {
		return nil, fmt.Errorf("no log outputs configured")
	}

	// Combine cores
	core := zapcore.NewTee(cores...)

	// Wrap with secret sanitizer for security
	sanitizedCore := NewSecretSanitizer(core)

	// Create logger with caller information
	logger := zap.New(sanitizedCore, zap.AddCaller(), zap.AddCallerSkip(1))

	return logger, nil
}

// SetupCommandLogger creates a logger for console commands with appropriate default levels
// serverCommand: if true, uses INFO level by default; if false, uses WARN level by default
func SetupCommandLogger(serverCommand bool, logLevel string, logToFile bool, logDir string) (*zap.Logger, error) {
	// Determine default log level based on command type
	defaultLevel := LogLevelWarn // Other commands default to WARN
	if serverCommand {
		defaultLevel = LogLevelInfo // Server command defaults to INFO
	}

	// Use provided level or fall back to command-specific default
	level := defaultLevel
	if logLevel != "" {
		level = logLevel
	}

	// Create config for command logger
	config := &config.LogConfig{
		Level:         level,
		EnableFile:    logToFile,
		EnableConsole: true, // Console always enabled for commands
		Filename:      "main.log",
		LogDir:        logDir,
		MaxSize:       10,
		MaxBackups:    5,
		MaxAge:        30,
		Compress:      true,
		JSONFormat:    false,
	}

	return SetupLogger(config)
}

// createFileCore creates a file-based logging core
func createFileCore(config *config.LogConfig, level zapcore.Level) (zapcore.Core, error) {
	core, _, err := createFileCoreWithCloser(config, level)
	return core, err
}

// createFileCoreWithCloser is createFileCore plus the sink's closer, for the
// callers that own a logger's lifetime (per-server upstream loggers, which
// otherwise hold one file handle per server for the life of the process).
func createFileCoreWithCloser(config *config.LogConfig, level zapcore.Level) (zapcore.Core, io.Closer, error) {
	sink, err := newRotatingSink(config)
	if err != nil {
		return nil, nil, err
	}
	writeSyncer := zapcore.WriteSyncer(sink)

	// Choose encoder based on format preference
	var encoder zapcore.Encoder
	if config.JSONFormat {
		encoder = getJSONEncoder()
	} else {
		encoder = getFileEncoder()
	}

	return zapcore.NewCore(
		encoder,
		writeSyncer,
		level,
	), sink, nil
}

// CreateRotatingWriteSyncer creates a rotation-backed file sink for a log config.
func CreateRotatingWriteSyncer(config *config.LogConfig) (zapcore.WriteSyncer, error) {
	return newRotatingSink(config)
}

// rotatingSink is the lumberjack-backed file sink behind every file logger.
// It is a WriteSyncer for zap and a Closer for whoever owns the logger's
// lifetime: lumberjack opens the file lazily on the first Write and reopens
// after Close, so closing an idle sink releases its handle at no cost to a
// later write.
type rotatingSink struct {
	*lumberjack.Logger
}

// Sync satisfies zapcore.WriteSyncer; lumberjack writes through to the OS
// file on every Write, so there is nothing buffered to flush.
func (s *rotatingSink) Sync() error { return nil }

// usedDirs holds the folders of all log files of this process.
var usedDirs struct {
	sync.Mutex
	paths []string
}

func rememberDir(dir string) {
	// Keep both the original spelling and the resolved folder. The rotating
	// sink keeps opening files through the original path, so if the link is
	// later pointed elsewhere mxcHiddenPaths needs the original spelling to
	// find the new target; the resolved path keeps the old target hidden (#2612).
	resolved := resolveDir(dir)
	usedDirs.Lock()
	defer usedDirs.Unlock()
	if !slices.Contains(usedDirs.paths, dir) {
		usedDirs.paths = append(usedDirs.paths, dir)
	}
	if resolved != "" && !slices.Contains(usedDirs.paths, resolved) {
		usedDirs.paths = append(usedDirs.paths, resolved)
	}
}

// UsedDirs returns every folder that this process has opened a log file in. A
// logger keeps its folder when log_dir changes without a restart.
func UsedDirs() []string {
	usedDirs.Lock()
	defer usedDirs.Unlock()
	return slices.Clone(usedDirs.paths)
}

func newRotatingSink(config *config.LogConfig) (*rotatingSink, error) {
	// Get log file path with custom directory support
	logFilePath, err := GetLogFilePathWithDir(config.LogDir, config.Filename)
	if err != nil {
		return nil, fmt.Errorf("failed to get log file path: %w", err)
	}
	rememberDir(filepath.Dir(logFilePath))

	// Create lumberjack logger for log rotation
	return &rotatingSink{Logger: &lumberjack.Logger{
		Filename:   logFilePath,
		MaxSize:    config.MaxSize,
		MaxBackups: config.MaxBackups,
		MaxAge:     config.MaxAge,
		Compress:   config.Compress,
	}}, nil
}

// getConsoleEncoder returns a console-friendly encoder
func getConsoleEncoder() zapcore.Encoder {
	encoderConfig := zap.NewDevelopmentEncoderConfig()
	encoderConfig.EncodeTime = zapcore.TimeEncoderOfLayout("2006-01-02 15:04:05")
	encoderConfig.EncodeLevel = zapcore.CapitalColorLevelEncoder
	encoderConfig.EncodeCaller = zapcore.ShortCallerEncoder
	return zapcore.NewConsoleEncoder(encoderConfig)
}

// getFileEncoder returns a file-friendly encoder (structured but readable)
func getFileEncoder() zapcore.Encoder {
	encoderConfig := zap.NewProductionEncoderConfig()
	encoderConfig.EncodeTime = zapcore.TimeEncoderOfLayout("2006-01-02T15:04:05.000Z07:00")
	encoderConfig.EncodeLevel = zapcore.CapitalLevelEncoder
	encoderConfig.EncodeCaller = zapcore.ShortCallerEncoder
	encoderConfig.ConsoleSeparator = " | "
	return zapcore.NewConsoleEncoder(encoderConfig)
}

// getJSONEncoder returns a JSON encoder for structured logging
func getJSONEncoder() zapcore.Encoder {
	encoderConfig := zap.NewProductionEncoderConfig()
	encoderConfig.EncodeTime = zapcore.TimeEncoderOfLayout(time.RFC3339)
	encoderConfig.EncodeLevel = zapcore.LowercaseLevelEncoder
	encoderConfig.EncodeCaller = zapcore.ShortCallerEncoder
	return zapcore.NewJSONEncoder(encoderConfig)
}

// LoggerInfo represents information about the logger setup
type LoggerInfo struct {
	LogDir        string    `json:"log_dir"`
	LogFile       string    `json:"log_file"`
	Level         string    `json:"level"`
	EnableFile    bool      `json:"enable_file"`
	EnableConsole bool      `json:"enable_console"`
	MaxSize       int       `json:"max_size"`
	MaxBackups    int       `json:"max_backups"`
	MaxAge        int       `json:"max_age"`
	Compress      bool      `json:"compress"`
	JSONFormat    bool      `json:"json_format"`
	CreatedAt     time.Time `json:"created_at"`
}

// GetLoggerInfo returns information about the current logger configuration
func GetLoggerInfo(config *config.LogConfig) (*LoggerInfo, error) {
	if config == nil {
		config = DefaultLogConfig()
	}

	logDir, err := GetLogDir()
	if err != nil {
		return nil, err
	}

	logFile, err := GetLogFilePath(config.Filename)
	if err != nil {
		return nil, err
	}

	return &LoggerInfo{
		LogDir:        logDir,
		LogFile:       logFile,
		Level:         config.Level,
		EnableFile:    config.EnableFile,
		EnableConsole: config.EnableConsole,
		MaxSize:       config.MaxSize,
		MaxBackups:    config.MaxBackups,
		MaxAge:        config.MaxAge,
		Compress:      config.Compress,
		JSONFormat:    config.JSONFormat,
		CreatedAt:     time.Now(),
	}, nil
}

// CreateTestWriter creates a writer for testing that captures both file and memory output
func CreateTestWriter() (io.Writer, *os.File, error) {
	// Create a temporary file for testing
	tmpFile, err := os.CreateTemp("", "mcpproxy-test-*.log")
	if err != nil {
		return nil, nil, err
	}

	// Return a multi-writer that writes to both the file and can be read back
	return tmpFile, tmpFile, nil
}

// CleanupTestWriter removes temporary test files
func CleanupTestWriter(file *os.File) error {
	if file != nil {
		filename := file.Name()
		file.Close()
		return os.Remove(filename)
	}
	return nil
}

// serverLogFilename builds the per-server log filename from a server name,
// sanitizing characters that would otherwise be interpreted as path separators.
// Official modelcontextprotocol/registry server names are namespace/name (e.g.
// "io.github.evidai/polymarket-guard"); without sanitizing the "/" the filename
// would resolve to a nested directory instead of a single flat log file
// (MCP-1111). All derivation sites (file writers + tail reader) must call this
// so writes and reads agree on the same path.
func serverLogFilename(serverName string) string {
	return fmt.Sprintf("server-%s.log", sanitizeServerLogName(serverName))
}

// ServerLogFilename is the exported accessor for the per-server log filename.
// Read sites outside this package (the REST/daemon log reader in internal/server
// and the no-daemon CLI file reader in cmd/mcpproxy) MUST derive the path through
// this helper so reads resolve to the same sanitized flat file the writers create
// for namespace/name registry servers (MCP-1111). Do not re-derive "server-%s.log"
// by hand at a call site.
func ServerLogFilename(serverName string) string {
	return serverLogFilename(serverName)
}

// sanitizeServerLogName replaces every character that is not safe in a single
// filename element with "_", keeping ASCII letters, digits, ".", "-" and "_".
// The result is always a single path element (no "/" or "\\"), so it can never
// escape the log directory or create nested directories.
func sanitizeServerLogName(serverName string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		case r == '.', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, serverName)
}

// CreateUpstreamServerLogger creates a logger for a specific upstream server.
// The caller cannot release its file sink; prefer NewUpstreamServerLogger
// wherever the logger has an owner with a teardown path.
func CreateUpstreamServerLogger(config *config.LogConfig, serverName string) (*zap.Logger, error) {
	logger, _, err := NewUpstreamServerLogger(config, serverName)
	return logger, err
}

// NewUpstreamServerLogger creates a logger for a specific upstream server and
// returns the closer of its file sink. Close it whenever the server is torn
// down or disconnected (issue #1266: an unclosed sink held one open handle per
// server for the life of the process, and on Windows pinned the file); a later
// write reopens the sink, so closing it on every disconnect is safe.
func NewUpstreamServerLogger(config *config.LogConfig, serverName string) (*zap.Logger, io.Closer, error) {
	if config == nil {
		config = DefaultLogConfig()
	}

	// Create a copy of the config for the upstream server
	serverConfig := *config
	serverConfig.Filename = serverLogFilename(serverName)
	serverConfig.EnableConsole = false // Upstream servers only log to file

	// Parse log level
	var level zapcore.Level
	switch serverConfig.Level {
	case LogLevelTrace:
		level = zap.DebugLevel // Map trace to debug level for maximum verbosity
	case LogLevelDebug:
		level = zap.DebugLevel
	case LogLevelInfo:
		level = zap.InfoLevel
	case LogLevelWarn:
		level = zap.WarnLevel
	case LogLevelError:
		level = zap.ErrorLevel
	default:
		level = zap.InfoLevel
	}

	// Create file core for upstream server
	fileCore, closer, err := createFileCoreWithCloser(&serverConfig, level)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create file core for upstream server %s: %w", serverName, err)
	}

	// Wrap with secret sanitizer for security
	sanitizedCore := NewSecretSanitizer(fileCore)

	// Create logger with server name prefix
	logger := zap.New(sanitizedCore, zap.AddCaller(), zap.AddCallerSkip(1))
	logger = logger.With(zap.String("server", serverName))

	return logger, closer, nil
}

// CreateCLIUpstreamServerLogger creates a logger for CLI debugging that outputs to console
func CreateCLIUpstreamServerLogger(config *config.LogConfig, serverName string) (*zap.Logger, error) {
	if config == nil {
		config = DefaultLogConfig()
	}

	// Create a copy of the config for CLI debugging
	serverConfig := *config
	serverConfig.Filename = serverLogFilename(serverName)
	serverConfig.EnableConsole = true // CLI debugging: enable console output
	serverConfig.EnableFile = false   // CLI debugging: disable file output for simplicity

	// Parse log level
	var level zapcore.Level
	switch serverConfig.Level {
	case LogLevelTrace:
		level = zap.DebugLevel // Map trace to debug level for maximum verbosity
	case LogLevelDebug:
		level = zap.DebugLevel
	case LogLevelInfo:
		level = zap.InfoLevel
	case LogLevelWarn:
		level = zap.WarnLevel
	case LogLevelError:
		level = zap.ErrorLevel
	default:
		level = zap.InfoLevel
	}

	var cores []zapcore.Core

	// Console output for CLI debugging
	if serverConfig.EnableConsole {
		consoleEncoder := getConsoleEncoder()
		consoleCore := zapcore.NewCore(
			consoleEncoder,
			zapcore.AddSync(os.Stderr),
			level,
		)
		cores = append(cores, consoleCore)
	}

	// File output (if enabled)
	if serverConfig.EnableFile {
		fileCore, err := createFileCore(&serverConfig, level)
		if err != nil {
			return nil, fmt.Errorf("failed to create file core for upstream server %s: %w", serverName, err)
		}
		cores = append(cores, fileCore)
	}

	if len(cores) == 0 {
		return nil, fmt.Errorf("no log outputs configured for CLI upstream server logger")
	}

	// Combine cores
	core := zapcore.NewTee(cores...)

	// Wrap with secret sanitizer for security
	sanitizedCore := NewSecretSanitizer(core)

	// Create logger with server name prefix
	logger := zap.New(sanitizedCore, zap.AddCaller(), zap.AddCallerSkip(1))
	logger = logger.With(zap.String("server", serverName))

	return logger, nil
}

// CreateHTTPLogger creates a logger specifically for HTTP API requests
func CreateHTTPLogger(config *config.LogConfig) (*zap.Logger, error) {
	if config == nil {
		config = DefaultLogConfig()
	}

	// Create a copy of the config for HTTP logging
	httpConfig := *config
	httpConfig.Filename = "http.log"
	httpConfig.EnableConsole = false // HTTP logs only go to file
	httpConfig.EnableFile = true

	// Parse log level
	var level zapcore.Level
	switch httpConfig.Level {
	case LogLevelTrace:
		level = zap.DebugLevel
	case LogLevelDebug:
		level = zap.DebugLevel
	case LogLevelInfo:
		level = zap.InfoLevel
	case LogLevelWarn:
		level = zap.WarnLevel
	case LogLevelError:
		level = zap.ErrorLevel
	default:
		level = zap.InfoLevel
	}

	// Create file core for HTTP logging
	fileCore, err := createFileCore(&httpConfig, level)
	if err != nil {
		return nil, fmt.Errorf("failed to create file core for HTTP logger: %w", err)
	}

	// Wrap with secret sanitizer for security
	sanitizedCore := NewSecretSanitizer(fileCore)

	// Create logger without caller info for cleaner HTTP logs
	logger := zap.New(sanitizedCore)
	logger = logger.With(zap.String("component", "http_api"))

	return logger, nil
}

// ReadUpstreamServerLogTail reads the last N lines from an upstream server log file
func ReadUpstreamServerLogTail(config *config.LogConfig, serverName string, lines int) ([]string, error) {
	if lines <= 0 {
		lines = 50
	}
	if lines > 500 {
		lines = 500
	}

	// Get log file path. A nil config (a caller that built config.Config{}
	// directly rather than through config.DefaultConfig(), which always sets
	// Logging) must fall through to GetLogFilePathWithDir's own empty-LogDir
	// OS-default behavior, never dereference a nil pointer.
	logDir := ""
	if config != nil {
		logDir = config.LogDir
	}
	filename := serverLogFilename(serverName)
	logFilePath, err := GetLogFilePathWithDir(logDir, filename)
	if err != nil {
		return nil, fmt.Errorf("failed to get log file path for server %s: %w", serverName, err)
	}

	// Check if file exists
	if _, err := os.Stat(logFilePath); os.IsNotExist(err) {
		return []string{}, nil // Return empty slice if file doesn't exist
	}

	// Read file
	file, err := os.Open(logFilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open log file for server %s: %w", serverName, err)
	}
	defer file.Close()

	// Read all lines
	var allLines []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		allLines = append(allLines, scanner.Text())
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to read log file for server %s: %w", serverName, err)
	}

	// Return last N lines
	if len(allLines) <= lines {
		return allLines, nil
	}

	return allLines[len(allLines)-lines:], nil
}
