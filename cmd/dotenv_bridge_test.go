package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	adkAgent "github.com/colinrgodsey/wackypub/pkg/agent"
	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

const bridgeRuntimeJSON = "{\"provider\":\"openai\",\"endpoint\":\"http://127.0.0.1:1\",\"model\":\"m\",\"apiKey\":\"k\"}"

func writeBridgeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write bridge test file: %v", err)
	}
}

func makeBridgeTestAgent(t *testing.T, wsDir, id, dotenv string, withFolder bool) string {
	t.Helper()
	agentDir := filepath.Join(wsDir, id)
	if !withFolder {
		return agentDir
	}
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatalf("create bridge test agent: %v", err)
	}
	writeBridgeTestFile(t, filepath.Join(agentDir, "AGENTS.md"), "bridge test agent", 0644)
	writeBridgeTestFile(t, filepath.Join(agentDir, adkAgent.AllowedAgentsFile), id+"\n", 0644)
	writeBridgeTestFile(t, filepath.Join(agentDir, "runtime.json"), bridgeRuntimeJSON, 0644)
	if dotenv != "" {
		writeBridgeTestFile(t, filepath.Join(agentDir, ".env"), dotenv, 0644)
	}
	return agentDir
}

func quoteBridgeTestArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func bridgeTestWrapperScript() string {
	return `#!/bin/sh
record=$1
shift
{
if [ "${WACKYPUB_TEST_BRIDGE_A+x}" = x ]; then printf 'agent_a=present\n'; else printf 'agent_a=missing\n'; fi
if [ "${WACKYPUB_TEST_BRIDGE_B+x}" = x ]; then printf 'agent_b=present\n'; else printf 'agent_b=missing\n'; fi
if [ "${WACKYPUB_TEST_BRIDGE_SHARED+x}" = x ]; then printf 'shared=present\n'; else printf 'shared=missing\n'; fi
if [ "${WACKYPUB_TEST_BRIDGE_UNSET+x}" = x ]; then printf 'unset=present\n'; else printf 'unset=missing\n'; fi
if [ "${WACKYPUB_TEST_BRIDGE_EMPTY+x}" != x ]; then printf 'empty=missing\n'; elif [ -z "${WACKYPUB_TEST_BRIDGE_EMPTY}" ]; then printf 'empty=empty\n'; else printf 'empty=nonempty\n'; fi
if [ "$PATH" = "$EXPECTED_PATH" ]; then printf 'path=preserved\n'; else printf 'path=changed\n'; fi
if [ "$HOME" = "$EXPECTED_HOME" ]; then printf 'home=preserved\n'; else printf 'home=changed\n'; fi
if [ "$TMPDIR" = "$EXPECTED_TMPDIR" ]; then printf 'tmpdir=preserved\n'; else printf 'tmpdir=changed\n'; fi
if [ "$LANG" = "$EXPECTED_LANG" ]; then printf 'lang=preserved\n'; else printf 'lang=changed\n'; fi
if [ "$WACKYPUB_BRIDGE_HOPS" = "1" ]; then printf 'hops=preserved\n'; else printf 'hops=changed\n'; fi
} > "$record"
exec "$@"
`
}

func unsetBridgeTestEnv(t *testing.T, name string) {
	t.Helper()
	old, ok := os.LookupEnv(name)
	if err := os.Unsetenv(name); err != nil {
		t.Fatalf("unset test environment: %v", err)
	}
	t.Cleanup(func() {
		if ok {
			_ = os.Setenv(name, old)
		} else {
			_ = os.Unsetenv(name)
		}
	})
}

func TestTCPServeBridgedAgentsDotEnvIsolation(t *testing.T) {
	frontWS := t.TempDir()
	backendWS := t.TempDir()
	writeBridgeTestFile(t, filepath.Join(frontWS, adkAgent.RootMarkerFile), "", 0644)
	writeBridgeTestFile(t, filepath.Join(backendWS, adkAgent.RootMarkerFile), "", 0644)
	writeBridgeTestFile(t, filepath.Join(frontWS, ".env"), "WACKYPUB_TEST_BRIDGE_SHARED=workspace-shared\nWACKYPUB_TEST_BRIDGE_UNSET=workspace-unset\nWACKYPUB_TEST_BRIDGE_EMPTY=workspace-empty\nPATH=/workspace-path\nHOME=/workspace-home\nTMPDIR=/workspace-tmp\nLANG=workspace-lang\nWACKYPUB_BRIDGE_HOPS=88\n", 0644)
	t.Setenv("WACKYPUB_TEST_BRIDGE_UNSET", "process-unset")
	t.Setenv("WACKYPUB_TEST_BRIDGE_EMPTY", "process-empty")
	unsetBridgeTestEnv(t, "WACKYPUB_TEST_BRIDGE_A")
	unsetBridgeTestEnv(t, "WACKYPUB_TEST_BRIDGE_B")
	t.Setenv("EXPECTED_PATH", os.Getenv("PATH"))
	t.Setenv("EXPECTED_HOME", os.Getenv("HOME"))
	t.Setenv("EXPECTED_TMPDIR", os.Getenv("TMPDIR"))
	t.Setenv("EXPECTED_LANG", os.Getenv("LANG"))
	t.Setenv("WACKYPUB_BRIDGE_HOPS", "0")

	agentA, agentB, folderless := "bridgeA", "bridgeB", "folderless"
	makeBridgeTestAgent(t, frontWS, agentA, "WACKYPUB_TEST_BRIDGE_A=agent-a-value\nunset WACKYPUB_TEST_BRIDGE_UNSET\nWACKYPUB_TEST_BRIDGE_EMPTY=\nPATH=/agent-path\nHOME=/agent-home\nTMPDIR=/agent-tmp\nLANG=agent-lang\nWACKYPUB_BRIDGE_HOPS=99\n", true)
	makeBridgeTestAgent(t, frontWS, agentB, "WACKYPUB_TEST_BRIDGE_B=agent-b-value\n", true)
	makeBridgeTestAgent(t, frontWS, folderless, "", false)
	for _, id := range []string{agentA, agentB, folderless} {
		makeBridgeTestAgent(t, backendWS, id, "", true)
	}

	scratch := t.TempDir()
	binPath := getWackypubBin(t)
	wrapperScript := bridgeTestWrapperScript()
	manifest := ""
	records := make(map[string]string)
	for _, id := range []string{agentA, agentB, folderless} {
		wrapper := filepath.Join(scratch, id+".sh")
		record := filepath.Join(scratch, id+".env")
		writeBridgeTestFile(t, wrapper, wrapperScript, 0755)
		records[id] = record
		manifest += fmt.Sprintf("%s: %s %s %s --ws %s stdio-serve\n", id, quoteBridgeTestArg(wrapper), quoteBridgeTestArg(record), quoteBridgeTestArg(binPath), quoteBridgeTestArg(backendWS))
	}
	writeBridgeTestFile(t, filepath.Join(frontWS, adkAgent.RemoteManifestFile), manifest, 0644)

	client, _, _ := spawnTCPServe(t, frontWS)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	for _, id := range []string{agentA, agentB} {
		id := id
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := client.InspectAgent(ctx, &agentv1.InspectAgentRequest{AgentId: id}); err != nil {
				errCh <- fmt.Errorf("inspect %s", id)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if _, err := client.InspectAgent(ctx, &agentv1.InspectAgentRequest{AgentId: folderless}); err != nil {
		t.Fatalf("inspect folderless bridged agent")
	}

	expected := map[string]string{
		agentA:     "agent_a=present\nagent_b=missing\nshared=present\nunset=missing\nempty=empty\npath=preserved\nhome=preserved\ntmpdir=preserved\nlang=preserved\nhops=preserved\n",
		agentB:     "agent_a=missing\nagent_b=present\nshared=present\nunset=present\nempty=nonempty\npath=preserved\nhome=preserved\ntmpdir=preserved\nlang=preserved\nhops=preserved\n",
		folderless: "agent_a=missing\nagent_b=missing\nshared=present\nunset=present\nempty=nonempty\npath=preserved\nhome=preserved\ntmpdir=preserved\nlang=preserved\nhops=preserved\n",
	}
	for id, record := range records {
		data, err := os.ReadFile(record)
		if err != nil {
			t.Fatalf("read bridge environment record for %s", id)
		}
		if string(data) != expected[id] {
			t.Errorf("bridge environment mismatch for %s", id)
		}
	}
}
