package testfixture

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createTempFile(t *testing.T, content string) string {
	t.Helper()
	file, err := os.CreateTemp("", "example")
	if err != nil {
		t.Fatalf("Failed to create temp file: %v", err)
	}
	defer file.Close()

	if _, err := file.WriteString(content); err != nil {
		t.Fatalf("Failed to write to temp file: %v", err)
	}

	return file.Name()
}

func createTempScript(t *testing.T, content string) string {
	t.Helper()
	scriptFile, err := os.CreateTemp("", "*.sh")
	if err != nil {
		t.Fatalf("Failed to create temp script: %v", err)
	}
	defer scriptFile.Close()

	if _, err := scriptFile.WriteString(content); err != nil {
		t.Fatalf("Failed to write to temp script: %v", err)
	}

	if err := os.Chmod(scriptFile.Name(), 0700); err != nil {
		t.Fatalf("Failed to make script executable: %v", err)
	}

	return scriptFile.Name()
}

func TestRunScriptWithInputFile(t *testing.T) {
	t.Setenv(EnvTestImage, "")

	t.Run("SuccessfulExecution", func(t *testing.T) {
		inputFilePath := createTempFile(t, "Hello world")
		defer os.Remove(inputFilePath)

		scriptFilePath := createTempScript(t, "#!/bin/sh\ncat")
		defer os.Remove(scriptFilePath)

		output, err := RunScriptWithInputFile(inputFilePath, scriptFilePath)
		if err != nil {
			t.Errorf("Expected no error, got %v", err)
		}

		expectedOutput := "Hello world"
		if string(output) != expectedOutput {
			t.Errorf("Expected %q, got %q", expectedOutput, output)
		}
	})

	t.Run("ScriptExecutionError", func(t *testing.T) {
		inputFilePath := createTempFile(t, "")
		defer os.Remove(inputFilePath)

		scriptFilePath := createTempScript(t, "#!/bin/sh\nexit 1")
		defer os.Remove(scriptFilePath)

		if _, err := RunScriptWithInputFile(inputFilePath, scriptFilePath); err == nil {
			t.Errorf("Expected an error, got none")
		}
	})

	t.Run("FileOpenError", func(t *testing.T) {
		scriptFilePath := createTempScript(t, "#!/bin/sh\ncat")
		defer os.Remove(scriptFilePath)

		if _, err := RunScriptWithInputFile("/tmp/ewefewg34234", scriptFilePath); err == nil {
			t.Errorf("Expected an error, got none")
		}
	})
}

func TestScriptBundledInBridgeImage(t *testing.T) {
	assert.True(t, ScriptBundledInBridgeImage("tekton-to-segment.sh"))
	assert.False(t, ScriptBundledInBridgeImage("not-a-real-script.sh"))
}

func TestRunRepoScriptContainerModeRejectsUnbundledScript(t *testing.T) {
	t.Setenv(EnvTestImage, "localhost/segment-bridge:test")
	t.Setenv(EnvContainerRuntime, "")

	scriptFilePath := createTempScript(t, "#!/bin/sh\necho hi")
	defer os.Remove(scriptFilePath)

	_, err := RunRepoScript(scriptFilePath, nil, os.Environ())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a script bundled")
}

func TestEnvSliceToMapLastWins(t *testing.T) {
	m := envSliceToMap([]string{"A=1", "B=2", "A=3"})
	assert.Equal(t, "3", m["A"])
	assert.Equal(t, "2", m["B"])
}

func TestRunOnHostTimesOutHungSubprocess(t *testing.T) {
	t.Setenv(EnvTestImage, "")
	// Ensure kcov is not involved so the test is deterministic.
	t.Setenv(EnvKcovOutputDir, "")

	script := createTempScript(t, "#!/bin/bash\nsleep 999")
	defer os.Remove(script)

	ctx, cancel := context.WithTimeout(
		context.Background(), 2*time.Second)
	defer cancel()

	_, err := runOnHost(ctx, script, nil, nil, nil)
	require.Error(t, err, "expected timeout error, got nil")
	assert.True(t, errors.Is(err, context.DeadlineExceeded),
		"expected DeadlineExceeded, got: %v", err)
	assert.Contains(t, err.Error(), "timed out")
}

func TestRunOnHostWithStderrTimesOutHungSubprocess(t *testing.T) {
	t.Setenv(EnvTestImage, "")
	t.Setenv(EnvKcovOutputDir, "")

	script := createTempScript(t, "#!/bin/bash\nsleep 999")
	defer os.Remove(script)

	ctx, cancel := context.WithTimeout(
		context.Background(), 2*time.Second)
	defer cancel()

	_, _, err := runOnHostWithStderr(ctx, script, nil, nil, nil)
	require.Error(t, err, "expected timeout error, got nil")
	assert.True(t, errors.Is(err, context.DeadlineExceeded),
		"expected DeadlineExceeded, got: %v", err)
	assert.Contains(t, err.Error(), "timed out")
}

func TestRunOnHostKcovTimeoutMessage(t *testing.T) {
	t.Setenv(EnvTestImage, "")

	kcovPath, err := exec.LookPath("kcov")
	if err != nil {
		t.Skip("kcov not installed — skipping kcov error message test")
	}

	// Create a script that hangs and set KCOV_OUTPUT_DIR so kcovWrap
	// wraps the command with kcov.
	script := createTempScript(t, "#!/bin/bash\nsleep 999")
	defer os.Remove(script)
	t.Setenv(EnvKcovOutputDir, t.TempDir())

	// Verify kcovWrap actually selects kcov.
	execPath, _ := kcovWrap(script, nil)
	if execPath != "kcov" {
		t.Skipf("kcovWrap did not select kcov (got %q); "+
			"kcov binary at %s may be unusable", execPath, kcovPath)
	}

	ctx, cancel := context.WithTimeout(
		context.Background(), 2*time.Second)
	defer cancel()

	_, runErr := runOnHost(ctx, script, nil, nil, nil)
	require.Error(t, runErr)
	assert.Contains(t, runErr.Error(), "kcov-wrapped script timed out")
	assert.Contains(t, runErr.Error(), "likely a kcov hang")
	assert.True(t, errors.Is(runErr, context.DeadlineExceeded))
}
