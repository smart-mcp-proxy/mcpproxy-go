package contracts

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateEnvKeys(t *testing.T) {
	require.NoError(t, ValidateEnvKeys(nil))
	require.NoError(t, ValidateEnvKeys(map[string]string{"API_KEY": "x=y", "lower_ok": ""}))

	for _, key := range []string{"", "SEARXNG_URL=http://elsewhere", "A\x00B", "="} {
		err := ValidateEnvKeys(map[string]string{"OK": "1", key: "v"})
		require.Error(t, err, "%q", key)
	}
}

// The part after '=' may be a credential pasted into the name: it never
// appears in the error.
func TestValidateEnvKeys_ErrorHidesWhatFollowsTheSeparator(t *testing.T) {
	for _, key := range []string{"AUTH=blue-finch-7", "AUTH\x00blue-finch-7"} {
		err := ValidateEnvKeys(map[string]string{key: "v"})
		require.Error(t, err)
		require.NotContains(t, err.Error(), "blue-finch-7")
		require.Contains(t, err.Error(), `"AUTH"`)
	}
}
