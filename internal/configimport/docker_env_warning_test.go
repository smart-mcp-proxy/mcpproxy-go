package configimport

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// In a shell, NAME=value in front of "docker run" reaches only the docker CLI.
// Imported, it is a server env var, which mcpproxy also passes into the
// container. The preview has to say so, unless the line already passes it.
func TestImport_DockerRunLeadingAssignmentWarning(t *testing.T) {
	for line, wantNames := range map[string][]string{
		`AWS_SESSION_TOKEN=hunter2 docker run -i --rm img`:             {"AWS_SESSION_TOKEN"},
		`B=hunter2 A=hunter2 /usr/local/bin/docker run -i img`:         {"A, B"},
		`TOKEN=hunter2 docker.exe run -i img`:                          {"TOKEN"},
		`TOKEN=hunter2 docker run -i -e TOKEN img`:                     nil,
		`TOKEN=hunter2 docker run -i --env TOKEN img`:                  nil,
		`TOKEN=hunter2 docker run -i --env=TOKEN img`:                  nil,
		`TOKEN=hunter2 docker run -i -e=TOKEN img`:                     nil,
		`TOKEN=hunter2 docker run -i -eTOKEN img`:                      nil,
		`TOKEN=hunter2 docker run -i -e TOKEN=other img`:               nil,
		`DOCKER_HOST=hunter2 TOKEN=hunter2 docker run -i -e TOKEN img`: {"DOCKER_HOST"},
		`TOKEN=hunter2 docker run -i -e TOKEN_2 img`:                   {"TOKEN"},
		`TOKEN=hunter2 docker compose up`:                              nil,
		`TOKEN=hunter2 npx demo run`:                                   nil,
		`docker run -i -e TOKEN img`:                                   nil,
	} {
		t.Run(line, func(t *testing.T) {
			result, err := Import([]byte(line), &ImportOptions{FormatHint: FormatCommand})
			require.NoError(t, err)
			require.Len(t, result.Imported, 1)
			warnings := strings.Join(result.Imported[0].Warnings, "\n")
			if wantNames == nil {
				assert.Empty(t, warnings)
				return
			}
			for _, name := range wantNames {
				assert.Contains(t, warnings, name+" ")
			}
			assert.Contains(t, warnings, "container")
			assert.NotContains(t, warnings, "hunter2")
		})
	}
}
