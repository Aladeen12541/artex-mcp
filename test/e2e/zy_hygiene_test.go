//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// labLogs returns a lab container's log (stdout and stderr).
func labLogs(ctx context.Context, container string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "docker", "exec", labContainer, "docker", "logs", container)
	return cmd.CombinedOutput()
}

// checkCanary asserts that canary appears in none of the places it must not
// reach: artex-mcp's and labupstream's logs, the turn-log database files,
// the setup state (manifest, env file, profiles list) and configuration, and
// the text of every MCP error the suite saw. Brain views may show it; they
// are not stored. Nothing here prints the canary or the scanned content.
func checkCanary(t *testing.T, ctx context.Context, canary, when string) {
	t.Helper()
	if canary == "" {
		t.Fatal("no canary")
	}
	needle := []byte(canary)
	scanned := 0
	scan := func(what string, data []byte) {
		scanned++
		if i := bytes.Index(data, needle); i >= 0 {
			t.Errorf("canary found %s in %s (byte %d of %d)", when, what, i, len(data))
		}
	}

	for _, c := range []string{mcpContainer, upstreamContainer} {
		out, err := labLogs(ctx, c)
		if err != nil {
			t.Errorf("logs of %s: %v", c, err)
			continue
		}
		scan("the log of "+c, out)
	}

	dir := t.TempDir()
	if err := snapshotData(ctx, dir); err != nil {
		t.Fatalf("snapshot artex-mcp's data: %v", err)
	}
	files, _ := os.ReadDir(dir)
	dbFiles := 0
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		scan("data file "+f.Name(), data)
		if strings.HasPrefix(f.Name(), "turnlog.db") {
			dbFiles++
		}
	}
	if dbFiles == 0 {
		t.Errorf("no turn-log database files in the snapshot (%d files)", len(files))
	}

	list, err := labExec(ctx, "sh", "-c", "find /lab/mcp -type f")
	if err != nil {
		t.Fatalf("list /lab/mcp: %v", err)
	}
	stateFiles := 0
	for _, p := range strings.Fields(string(list)) {
		data, err := labExec(ctx, "cat", p)
		if err != nil {
			t.Errorf("read %s: %v", p, err)
			continue
		}
		scan(p, data)
		if strings.HasPrefix(p, labStateDir+"/") {
			stateFiles++
		}
	}
	if stateFiles == 0 {
		t.Errorf("no setup state files under %s", labStateDir)
	}

	mcpErrors.Lock()
	errs := append([]string(nil), mcpErrors.texts...)
	mcpErrors.Unlock()
	for i, e := range errs {
		scan("MCP error #"+strconv.Itoa(i), []byte(e))
	}
	t.Logf("canary %s: scanned %d sources (2 logs, %d data files, %d files under /lab/mcp, %d MCP error texts)", when, scanned, len(files), len(strings.Fields(string(list))), len(errs))
}

// TestZHygiene runs once every scenario has run. An agent sends brain_reply
// arguments that fail its schema and carry a fresh canary: a tool call whose
// command holds a credential, sent as an object where tool_calls must be an
// array. The call is refused before any tool runs, and the refusal is
// audited as a deny row that names the argument at fault, never its value.
// Then the canary scan runs for that canary and again for E1's.
func TestZHygiene(t *testing.T) {
	s := getSuite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	canary := newCanary()
	b := newBrain(t, ctx, labelA, s.token(labelA))
	sent := time.Now().Add(-time.Second) // the lab shares the host's clock
	r, err := b.call(ctx, "brain_reply", map[string]any{
		"session": "exp1-goals", "lease": "e2e-hygiene",
		"tool_calls": map[string]any{"name": "Bash", "arguments": map[string]any{
			"command": "curl -s -u e2e-user:" + canary + " " + targetURL,
		}},
	})
	switch {
	case err != nil:
		t.Fatalf("brain_reply with invalid arguments: %s", strings.ReplaceAll(err.Error(), canary, "<canary>"))
	case !r.IsError:
		t.Fatal("brain_reply accepted tool_calls given as an object")
	}
	me := principalOf(t, ctx, s.token(labelA))
	var deny *actionRow
	err = waitFor(ctx, time.Second, func() (bool, error) {
		for _, a := range actionsSince(t, ctx, sent) {
			if a.Operation == "brain_reply" && a.Principal == me && a.Decision == "deny" {
				deny = &a
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		t.Fatalf("no deny row for the refused brain_reply in the audit log: %v", err)
	}
	if deny.Outcome != "invalid_arguments" || deny.ArgPath != "/tool_calls" || deny.Task != 0 {
		t.Errorf("audit: brain_reply deny row outcome %q, arg_path %q, task %d; want invalid_arguments, /tool_calls, 0",
			deny.Outcome, deny.ArgPath, deny.Task)
	}
	t.Logf("refused brain_reply: a %d-byte error result, audited as %s/%s at %s", len(r.Text), deny.Decision, deny.Outcome, deny.ArgPath)

	checkCanary(t, ctx, canary, "after a refused brain_reply")
	if e1Canary == "" {
		t.Log("E1 did not run in this process: its canary is not rescanned")
		return
	}
	checkCanary(t, ctx, e1Canary, "after all scenarios")
}

// TestContainerHardening checks, inside the lab, that artex-mcp and the lab
// services run as a non-root user with a read-only root filesystem, no
// capabilities and no-new-privileges: both as configured (docker inspect)
// and as the kernel sees the running process (/proc/<pid>/status).
func TestContainerHardening(t *testing.T) {
	getSuite(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, c := range []string{mcpContainer, upstreamContainer, "lab-labtarget-1"} {
		out, err := labExec(ctx, "docker", "inspect", c)
		if err != nil {
			t.Errorf("inspect %s: %v", c, err)
			continue
		}
		var info []struct {
			Config struct {
				User string `json:"User"`
			} `json:"Config"`
			State struct {
				Running bool `json:"Running"`
				Pid     int  `json:"Pid"`
			} `json:"State"`
			HostConfig struct {
				ReadonlyRootfs bool     `json:"ReadonlyRootfs"`
				CapDrop        []string `json:"CapDrop"`
				CapAdd         []string `json:"CapAdd"`
				SecurityOpt    []string `json:"SecurityOpt"`
				Privileged     bool     `json:"Privileged"`
				PortBindings   map[string][]struct {
					HostIP   string `json:"HostIp"`
					HostPort string `json:"HostPort"`
				} `json:"PortBindings"`
			} `json:"HostConfig"`
		}
		if err := json.Unmarshal(out, &info); err != nil || len(info) != 1 {
			t.Errorf("inspect %s: %v", c, err)
			continue
		}
		in := info[0]
		hc := in.HostConfig
		user := in.Config.User
		uid, _, _ := strings.Cut(user, ":")
		if user == "" || uid == "0" || uid == "root" {
			t.Errorf("%s: user %q, want a non-root user", c, user)
		}
		if !hc.ReadonlyRootfs {
			t.Errorf("%s: root filesystem is writable", c)
		}
		if !contains(hc.CapDrop, "ALL") || len(hc.CapAdd) != 0 {
			t.Errorf("%s: cap_drop %v cap_add %v, want ALL dropped and none added", c, hc.CapDrop, hc.CapAdd)
		}
		if !contains(hc.SecurityOpt, "no-new-privileges:true") && !contains(hc.SecurityOpt, "no-new-privileges") {
			t.Errorf("%s: security_opt %v lacks no-new-privileges", c, hc.SecurityOpt)
		}
		if hc.Privileged {
			t.Errorf("%s: privileged", c)
		}
		if !in.State.Running || in.State.Pid == 0 {
			t.Errorf("%s: not running", c)
			continue
		}
		proc, err := labExec(ctx, "cat", "/proc/"+strconv.Itoa(in.State.Pid)+"/status")
		if err != nil {
			t.Errorf("%s: read its process status: %v", c, err)
			continue
		}
		fields := map[string]string{}
		for _, line := range strings.Split(string(proc), "\n") {
			if k, v, ok := strings.Cut(line, ":"); ok {
				fields[k] = strings.Join(strings.Fields(v), " ")
			}
		}
		if f := strings.Fields(fields["Uid"]); len(f) == 0 || f[0] == "0" || f[1] == "0" {
			t.Errorf("%s: process uids %q", c, fields["Uid"])
		}
		for _, k := range []string{"CapEff", "CapPrm", "CapBnd"} {
			if strings.Trim(fields[k], "0") != "" {
				t.Errorf("%s: %s %s, want none", c, k, fields[k])
			}
		}
		if fields["NoNewPrivs"] != "1" {
			t.Errorf("%s: NoNewPrivs %q", c, fields["NoNewPrivs"])
		}
		ports := []string{}
		for p, bs := range hc.PortBindings {
			for _, b := range bs {
				ports = append(ports, p+"→"+b.HostIP+":"+b.HostPort)
			}
		}
		if c == mcpContainer && (len(ports) != 1 || !strings.HasPrefix(ports[0], "8795/tcp→")) {
			t.Errorf("%s publishes %v, want only the MCP port 8795", c, ports)
		}
		if c != mcpContainer && len(ports) != 0 {
			t.Errorf("%s publishes %v, want nothing", c, ports)
		}
		t.Logf("%s: user %s, uid %s, read-only root, cap_drop %v, CapEff %s, NoNewPrivs %s, published %v",
			c, user, strings.Fields(fields["Uid"])[0], hc.CapDrop, fields["CapEff"], fields["NoNewPrivs"], ports)
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
