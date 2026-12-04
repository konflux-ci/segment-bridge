package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/redhat-appstudio/segment-bridge.git/containerfixture"
	"github.com/redhat-appstudio/segment-bridge.git/kwok"
	"github.com/redhat-appstudio/segment-bridge.git/testfixture"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
)

const scriptPath = "../scripts/fetch-component-records.sh"

const sampleDir = "testdata/component-samples"

// Match fetch-namespace-records wait style (deadline + poll + diagnostic on timeout).
const waitComponentTimeout = 10 * time.Second
const waitComponentPoll = 100 * time.Millisecond

var componentGroupKind = schema.GroupKind{Group: "appstudio.redhat.com", Kind: "Component"}

const componentAPIVersion = "v1alpha1"

func buildRestConfig(t *testing.T) *rest.Config {
	t.Helper()
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	configOverrides := &clientcmd.ConfigOverrides{}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, configOverrides).ClientConfig()
	require.NoError(t, err, "build rest config from KUBECONFIG")
	return config
}

// waitForComponentRESTMapping polls until the API server serves Component (CRD
// established) and RESTMapper resolves it, matching the readiness style of
// waitForTenantNamespaces.
func waitForComponentRESTMapping(ctx context.Context, t *testing.T, disco discovery.CachedDiscoveryInterface) *restmapper.DeferredDiscoveryRESTMapper {
	t.Helper()
	deadline := time.Now().Add(waitComponentTimeout)
	var lastErr error
	for time.Now().Before(deadline) {
		disco.Invalidate()
		m := restmapper.NewDeferredDiscoveryRESTMapper(disco)
		_, lastErr = m.RESTMapping(componentGroupKind, componentAPIVersion)
		if lastErr == nil {
			return m
		}
		select {
		case <-ctx.Done():
			require.Fail(t, "context cancelled while waiting for Component RESTMapping")
		case <-time.After(waitComponentPoll):
		}
	}
	require.Fail(t, fmt.Sprintf("timeout waiting for Component RESTMapping after %v: %v",
		waitComponentTimeout, lastErr))
	return nil
}

// waitForComponentPresent polls until Get(componentName) in namespace succeeds.
func waitForComponentPresent(ctx context.Context, t *testing.T, dynClient dynamic.Interface, mapper *restmapper.DeferredDiscoveryRESTMapper, namespace, componentName string) {
	t.Helper()
	mapping, err := mapper.RESTMapping(componentGroupKind, componentAPIVersion)
	require.NoError(t, err, "RESTMapping for Component before wait")
	gvr := mapping.Resource
	ri := dynClient.Resource(gvr).Namespace(namespace)
	deadline := time.Now().Add(waitComponentTimeout)
	var lastErr error
	for time.Now().Before(deadline) {
		_, lastErr = ri.Get(ctx, componentName, metav1.GetOptions{})
		if lastErr == nil {
			return
		}
		if !errors.IsNotFound(lastErr) {
			require.NoError(t, lastErr, "unexpected error waiting for Component %s/%s", namespace, componentName)
		}
		select {
		case <-ctx.Done():
			require.Fail(t, fmt.Sprintf("context cancelled while waiting for Component %s/%s", namespace, componentName))
		case <-time.After(waitComponentPoll):
		}
	}
	require.Fail(t, fmt.Sprintf("timeout waiting for Component %s/%s after %v: %v",
		namespace, componentName, waitComponentTimeout, lastErr))
}

// applyComponentSampleDir applies each YAML in sampleDir in sorted order (CRD first).
func applyComponentSampleDir(t *testing.T, inputDir string) {
	t.Helper()
	ctx := context.Background()
	config := buildRestConfig(t)

	clientset, err := kubernetes.NewForConfig(config)
	require.NoError(t, err, "create kubernetes clientset")
	require.Eventually(t, func() bool {
		_, err := clientset.Discovery().RESTClient().Get().AbsPath("/readyz").DoRaw(ctx)
		return err == nil
	}, 30*time.Second, 200*time.Millisecond, "Kwok API must be ready")
	dynClient, err := dynamic.NewForConfig(config)
	require.NoError(t, err, "create dynamic client")
	disco := memory.NewMemCacheClient(clientset.Discovery())
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(disco)

	entries, err := os.ReadDir(inputDir)
	require.NoError(t, err, "read input dir %s", inputDir)
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		nameLower := strings.ToLower(e.Name())
		if !strings.HasSuffix(nameLower, ".yaml") && !strings.HasSuffix(nameLower, ".yml") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)

	for _, name := range names {
		path := filepath.Join(inputDir, name)
		data, err := os.ReadFile(path)
		require.NoError(t, err, "read %s", path)
		decoder := yaml.NewDecoder(bytes.NewReader(data))
		for {
			var doc map[string]interface{}
			if err := decoder.Decode(&doc); err == io.EOF {
				break
			}
			require.NoError(t, err, "decode YAML doc in %s", path)
			if len(doc) == 0 {
				continue
			}
			obj := &unstructured.Unstructured{Object: doc}
			unstructured.RemoveNestedField(obj.Object, "metadata", "resourceVersion")
			unstructured.RemoveNestedField(obj.Object, "metadata", "uid")
			unstructured.RemoveNestedField(obj.Object, "metadata", "creationTimestamp")
			unstructured.RemoveNestedField(obj.Object, "metadata", "selfLink")
			gvk := obj.GroupVersionKind()
			if gvk.Empty() || gvk.Kind == "" {
				continue
			}
			mapping, err := mapper.RESTMapping(schema.GroupKind{Group: gvk.Group, Kind: gvk.Kind}, gvk.Version)
			require.NoError(t, err, "rest mapping for %s in %s", gvk, path)
			gvr := mapping.Resource
			var ri dynamic.ResourceInterface
			ns := obj.GetNamespace()
			if mapping.Scope.Name() == meta.RESTScopeNameNamespace && ns != "" {
				ri = dynClient.Resource(gvr).Namespace(ns)
			} else {
				ri = dynClient.Resource(gvr)
			}
			_, err = ri.Create(ctx, obj, metav1.CreateOptions{})
			if errors.IsAlreadyExists(err) {
				existing, getErr := ri.Get(ctx, obj.GetName(), metav1.GetOptions{})
				require.NoError(t, getErr, "get existing resource for replace in %s", path)
				obj.SetResourceVersion(existing.GetResourceVersion())
				_, err = ri.Update(ctx, obj, metav1.UpdateOptions{})
			}
			require.NoError(t, err, "apply resource from %s", path)

			if gvk.Kind == "CustomResourceDefinition" {
				mapper = waitForComponentRESTMapping(ctx, t, disco)
			}
			if gvk.Kind == "Component" {
				waitForComponentPresent(ctx, t, dynClient, mapper, obj.GetNamespace(), obj.GetName())
			}
		}
	}
}

func TestFetchComponentRecords(t *testing.T) {
	// The stub tests cover the paging branches under kcov. This test compares
	// the real API output with the previous CLI projection.
	t.Setenv(testfixture.EnvKcovOutputDir, "")
	containerfixture.WithServiceContainer(t, kwok.KwokServiceManifest, func(deployment containerfixture.FixtureInfo) {
		require.NoError(t, kwok.SetKubeconfigWithPort(deployment.WebPort))
		applyComponentSampleDir(t, sampleDir)

		client, err := dynamic.NewForConfig(buildRestConfig(t))
		require.NoError(t, err)
		components := client.Resource(schema.GroupVersionResource{
			Group: "appstudio.redhat.com", Version: componentAPIVersion, Resource: "components",
		}).Namespace("default")
		sample, err := components.Get(t.Context(), "kwok-test-component", metav1.GetOptions{})
		require.NoError(t, err)
		for i := range 100 {
			component := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": sample.GetAPIVersion(),
				"kind":       sample.GetKind(),
				"spec":       sample.Object["spec"],
			}}
			component.SetName(fmt.Sprintf("page-component-%03d", i))
			_, err := components.Create(t.Context(), component, metav1.CreateOptions{})
			require.NoError(t, err)
		}

		baseline, err := exec.Command("kubectl", "get", "components.appstudio.redhat.com", "-A", "-o", "json").Output()
		require.NoError(t, err)
		var list struct {
			Items []map[string]interface{} `json:"items"`
		}
		require.NoError(t, json.Unmarshal(baseline, &list))
		require.Len(t, list.Items, 101)

		now := time.Now().UTC().Format(time.RFC3339)
		env := append(os.Environ(), "COMPONENT_NOW_ISO="+now)
		output, stderr, err := testfixture.RunRepoScriptWithStderr(scriptPath, nil, env)
		require.NoError(t, err, "stderr: %s", stderr)
		lines := strings.Split(strings.TrimSpace(string(output)), "\n")
		require.Len(t, lines, 101)
		actual := make([]map[string]interface{}, 0, len(lines))
		for _, line := range lines {
			var component map[string]interface{}
			require.NoError(t, json.Unmarshal([]byte(line), &component))
			actual = append(actual, component)
		}
		assert.ElementsMatch(t, list.Items, actual)
	})
}

// TestFetchComponentRecordsExitsZeroWhenComponentCRDNotInstalled ensures the
// pipeline does not fail when the Component API is absent (no CRD on cluster).
// Kwok starts without our test CRD; we never apply component-samples here.
// Uses testfixture.RunRepoScriptWithStderr so the run goes through RunRepoScript
// (kcov instruments the is_component_api_missing_error path) and stderr is
// captured to verify the expected skip warning is emitted.
func TestFetchComponentRecordsExitsZeroWhenComponentCRDNotInstalled(t *testing.T) {
	containerfixture.WithServiceContainer(t, kwok.KwokServiceManifest, func(deployment containerfixture.FixtureInfo) {
		require.NoError(t, kwok.SetKubeconfigWithPort(deployment.WebPort))
		client, err := discovery.NewDiscoveryClientForConfig(buildRestConfig(t))
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			_, err := client.ServerVersion()
			return err == nil
		}, waitComponentTimeout, waitComponentPoll, "Kwok API never became ready")
		now := time.Now().UTC().Format(time.RFC3339)
		merged := append(os.Environ(), "COMPONENT_NOW_ISO="+now)
		out, stderr, err := testfixture.RunRepoScriptWithStderr(scriptPath, nil, merged)
		require.NoError(t, err,
			"script must exit 0 when Component API is absent (stderr=%q)", string(stderr))
		assert.Empty(t, strings.TrimSpace(string(out)), "stdout must be empty when skipping")
		assert.Contains(t, strings.ToLower(string(stderr)), "skipping",
			"expected skip WARNING on stderr")
	})
}

func componentStubEnv(t *testing.T, stubDir string, extra map[string]string) []string {
	t.Helper()
	t.Setenv(testfixture.EnvTestImage, "")
	env := testfixture.EnvWithStubPath(stubDir)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(""), 0o600))
	env = append(env, "KUBECONFIG="+kubeconfig)
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

func TestComponentAPIMissingError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires GNU date -d (Linux only)")
	}
	stubDir := t.TempDir()
	testfixture.WriteKubectlOcStubs(t, stubDir, `#!/bin/bash
echo 'error: the server doesn'\''t have a resource type "components.appstudio.redhat.com"' >&2
exit 1
`)
	env := componentStubEnv(t, stubDir, map[string]string{
		"COMPONENT_NOW_ISO": "2024-06-01T12:00:00Z",
	})
	out, stderr, err := testfixture.RunRepoScriptWithStderr(scriptPath, nil, env)
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(out)))
	assert.Contains(t, strings.ToLower(string(stderr)), "warning")
	assert.Contains(t, strings.ToLower(string(stderr)), "skipping")
}

func TestComponentRBACForbidden(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires GNU date -d (Linux only)")
	}
	stubDir := t.TempDir()
	testfixture.WriteKubectlOcStubs(t, stubDir, `#!/bin/bash
echo 'Error from server (Forbidden): components.appstudio.redhat.com is forbidden' >&2
exit 1
`)
	env := componentStubEnv(t, stubDir, map[string]string{
		"COMPONENT_NOW_ISO": "2024-06-01T12:00:00Z",
	})
	_, stderr, err := testfixture.RunRepoScriptWithStderr(scriptPath, nil, env)
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(string(stderr)), "error")
	assert.Contains(t, string(stderr), "forbidden")
}

func TestComponentJqFailure(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires GNU date -d (Linux only)")
	}
	stubDir := t.TempDir()
	testfixture.WriteKubectlOcStubs(t, stubDir, `#!/bin/bash
echo 'not json'
exit 0
`)
	env := componentStubEnv(t, stubDir, map[string]string{
		"COMPONENT_NOW_ISO": "2024-06-01T12:00:00Z",
	})
	_, stderr, err := testfixture.RunRepoScriptWithStderr(scriptPath, nil, env)
	require.Error(t, err)
	assert.Contains(t, string(stderr), "jq failed")
}

func TestComponentKubectlWarnings(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires GNU date -d (Linux only)")
	}
	stubDir := t.TempDir()
	testfixture.WriteKubectlOcStubs(t, stubDir, `#!/bin/bash
echo '{"items":[]}'
echo 'W0923 warning: deprecated API' >&2
exit 0
`)
	env := componentStubEnv(t, stubDir, map[string]string{
		"COMPONENT_NOW_ISO": "2024-06-01T12:00:00Z",
	})
	out, stderr, err := testfixture.RunRepoScriptWithStderr(scriptPath, nil, env)
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(out)))
	assert.Contains(t, string(stderr), "deprecated API")
}

func TestComponentEmptyResults(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires GNU date -d (Linux only)")
	}
	stubDir := t.TempDir()
	testfixture.WriteKubectlOcStubs(t, stubDir, `#!/bin/bash
echo '{"items":[]}'
exit 0
`)
	env := componentStubEnv(t, stubDir, map[string]string{
		"COMPONENT_NOW_ISO":      "2024-06-01T12:00:00Z",
		"COMPONENT_RECENT_HOURS": "4",
	})
	out, err := testfixture.RunRepoScript(scriptPath, nil, env)
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(out)))
}

func TestComponentAPIFQNameNotFound(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires GNU date -d (Linux only)")
	}
	stubDir := t.TempDir()
	testfixture.WriteKubectlOcStubs(t, stubDir, `#!/bin/bash
echo 'error: the server could not find the requested resource "components.appstudio.redhat.com"' >&2
exit 1
`)
	env := componentStubEnv(t, stubDir, map[string]string{
		"COMPONENT_NOW_ISO": "2024-06-01T12:00:00Z",
	})
	out, stderr, err := testfixture.RunRepoScriptWithStderr(scriptPath, nil, env)
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(out)))
	assert.Contains(t, strings.ToLower(string(stderr)), "warning")
	assert.Contains(t, strings.ToLower(string(stderr)), "skipping")
}

func TestComponentAPINoMatchesForKind(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires GNU date -d (Linux only)")
	}
	stubDir := t.TempDir()
	testfixture.WriteKubectlOcStubs(t, stubDir, `#!/bin/bash
echo 'error: no matches for kind "Component" in version "appstudio.redhat.com/v1alpha1"' >&2
exit 1
`)
	env := componentStubEnv(t, stubDir, map[string]string{
		"COMPONENT_NOW_ISO": "2024-06-01T12:00:00Z",
	})
	out, stderr, err := testfixture.RunRepoScriptWithStderr(scriptPath, nil, env)
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(out)))
	assert.Contains(t, strings.ToLower(string(stderr)), "warning")
	assert.Contains(t, strings.ToLower(string(stderr)), "skipping")
}

func TestComponentAPIGenericError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires GNU date -d (Linux only)")
	}
	stubDir := t.TempDir()
	testfixture.WriteKubectlOcStubs(t, stubDir, `#!/bin/bash
echo 'Error: connection timed out' >&2
exit 1
`)
	env := componentStubEnv(t, stubDir, map[string]string{
		"COMPONENT_NOW_ISO": "2024-06-01T12:00:00Z",
	})
	_, stderr, err := testfixture.RunRepoScriptWithStderr(scriptPath, nil, env)
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(string(stderr)), "error")
}

func TestComponentNoKubectlNoOc(t *testing.T) {
	env := testfixture.MinimalHostEnvWithoutKubectl(t)
	_, stderr, err := testfixture.RunRepoScriptWithStderr(scriptPath, nil, env)
	require.Error(t, err)
	assert.Contains(t, string(stderr), "oc or kubectl required")
}
