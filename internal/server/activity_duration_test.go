package server

import (
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

var (
	measuredForTest    = runtime.MeasuredDuration(time.Millisecond)
	notMeasuredForTest = runtime.NotMeasured()
)
