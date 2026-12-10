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
