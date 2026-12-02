package target

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// On Unix a backslash is a file-name character, so "~\work" is a relative
// path the core would not expand: the config's data_dir is refused.
func TestStdioConfigDataDirTildeBackslashRelativeOnUnix(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("Unix only")
	}
	in := input(t, nil)
	writeConfig(t, filepath.Join(in.Home, ".mcpproxy"), `{"data_dir":"~\\work"}`)
	_, err := Resolve(in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "absolute path")
	assert.False(t, HomeRelative(`~\work`))
	assert.True(t, HomeRelative("~/work"))
	assert.Equal(t, `~\work`, expandHome(`~\work`, in.Home))
}
