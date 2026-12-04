package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/redhat-appstudio/segment-bridge.git/testfixture"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Capture stdout even on failure so the tests detect incomplete exports.
func runComponentPaginationStub(t *testing.T, stub string) (string, string, error) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("requires GNU date -d (Linux only)")
	}
	stubDir := t.TempDir()
	testfixture.WriteKubectlOcStubs(t, stubDir, stub)
	env := componentStubEnv(t, stubDir, map[string]string{
		"COMPONENT_NOW_ISO":      "2024-06-01T12:00:00Z",
		"COMPONENT_RECENT_HOURS": "4",
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, scriptPath)
	if outputDir := os.Getenv(testfixture.EnvKcovOutputDir); outputDir != "" {
		if kcov, err := exec.LookPath("kcov"); err == nil {
			absScript, err := filepath.Abs(scriptPath)
			require.NoError(t, err)
			cmd = exec.CommandContext(ctx, kcov, "--include-path="+filepath.Dir(absScript), outputDir, absScript)
		}
	}
	cmd.Env = env
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	require.NoError(t, ctx.Err(), "Component pagination did not terminate")
	return stdout.String(), stderr.String(), err
}

func TestComponentFetchesAllPagesAndPreservesSelection(t *testing.T) {
	out, stderr, err := runComponentPaginationStub(t, `#!/bin/bash
case "${*: -1}" in
  '/apis/appstudio.redhat.com/v1alpha1/components?limit=100')
    echo '{"metadata":{"continue":"next+token/="},"items":[{"kind":"Component","metadata":{"name":"first","uid":"uid-first","creationTimestamp":"2024-06-01T11:00:00Z","managedFields":[{"time":"2024-06-01T11:30:00Z"}]}},{"kind":"Component","metadata":{"name":"old","creationTimestamp":"2024-06-01T07:59:59Z","managedFields":[{"time":"2024-06-01T11:30:00Z"}]}}]}'
    ;;
  '/apis/appstudio.redhat.com/v1alpha1/components?limit=100&continue=next%2Btoken%2F%3D')
    echo '{"metadata":{"continue":"last"},"items":[]}'
    ;;
  '/apis/appstudio.redhat.com/v1alpha1/components?limit=100&continue=last')
    echo '{"metadata":{},"items":[{"kind":"Component","metadata":{"name":"boundary","uid":"uid-boundary","creationTimestamp":"2024-06-01T08:00:00Z"}}]}'
    ;;
  *) echo 'expected a bounded raw Component list request' >&2; exit 1 ;;
esac
`)
	require.NoError(t, err, "stderr: %s", stderr)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 2)
	assert.JSONEq(t, `{"kind":"Component","metadata":{"name":"first","uid":"uid-first","creationTimestamp":"2024-06-01T11:00:00Z"}}`, lines[0])
	assert.JSONEq(t, `{"kind":"Component","metadata":{"name":"boundary","uid":"uid-boundary","creationTimestamp":"2024-06-01T08:00:00Z"}}`, lines[1])
}

func TestComponentPaginationRejectsIncompleteLists(t *testing.T) {
	for _, tc := range []struct {
		name       string
		response   string
		diagnostic string
	}{
		{"expired", "echo 'Error from server (Expired): continue parameter is too old' >&2; exit 1", "Expired"},
		{"missing later page", "echo 'Error from server (NotFound): the server could not find the requested resource' >&2; exit 1", "NotFound"},
		{"repeated token", `echo '{"metadata":{"continue":"next"},"items":[]}'`, "repeated continue token"},
		{"malformed list", `echo '{"metadata":{}}'`, "jq failed"},
		{"invalid token", `echo '{"metadata":{"continue":false},"items":[]}'`, "jq failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, stderr, err := runComponentPaginationStub(t, `#!/bin/bash
case "${*: -1}" in
  '/apis/appstudio.redhat.com/v1alpha1/components?limit=100')
    echo '{"metadata":{"continue":"next"},"items":[{"kind":"Component","metadata":{"name":"first","creationTimestamp":"2024-06-01T11:00:00Z"}}]}'
    ;;
  '/apis/appstudio.redhat.com/v1alpha1/components?limit=100&continue=next')
    `+tc.response+`
    ;;
  *) echo 'expected a bounded raw Component list request' >&2; exit 1 ;;
esac
`)
			require.Error(t, err)
			assert.Empty(t, out)
			assert.Contains(t, stderr, tc.diagnostic)
		})
	}
}

func TestComponentPaginationSkipsMissingRawAPI(t *testing.T) {
	out, stderr, err := runComponentPaginationStub(t, `#!/bin/bash
echo 'Error from server (NotFound): the server could not find the requested resource' >&2
exit 1
`)
	require.NoError(t, err)
	assert.Empty(t, out)
	assert.Contains(t, stderr, "skipping component fetch")
}
