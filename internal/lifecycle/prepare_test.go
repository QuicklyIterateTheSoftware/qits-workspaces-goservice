package lifecycle

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFirstRunExpressionsDistinguishVoiceRequestsWhileLockedFromFlags(t *testing.T) {
	check := firstRunCheck(firstRunConfig)
	if !strings.Contains(check, `(getpath(["voiceRequestsWhileLocked"]) != null)`) {
		t.Errorf("firstRunCheck should accept both true and false for voiceRequestsWhileLocked, got: %s", check)
	}
	if !strings.Contains(check, `(getpath(["hasCompletedOnboarding"]) == true)`) {
		t.Errorf("firstRunCheck should still require true for force-true flags, got: %s", check)
	}

	merge := firstRunMerge(firstRunConfig)
	if !strings.Contains(merge, `[["voiceRequestsWhileLocked"], true, false]`) {
		t.Errorf("firstRunMerge should pass $f=false for voiceRequestsWhileLocked, got: %s", merge)
	}
	if !strings.Contains(merge, `[["hasCompletedOnboarding"], true, true]`) {
		t.Errorf("firstRunMerge should pass $f=true for force-true flags, got: %s", merge)
	}
	if !strings.Contains(merge, `if getpath($p) == null or ($f and getpath($p) == false) then setpath($p; $x) else . end`) {
		t.Errorf("firstRunMerge predicate mismatch: %s", merge)
	}
}

func runFirstRunScript(t *testing.T, dir string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command("sh", "-c", "set -u\n"+firstRunScript())
	cmd.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+dir)
	return cmd.CombinedOutput()
}

func TestFirstRunScriptWithJQ(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available on PATH")
	}

	fullSettings := `{"skipDangerousModePermissionPrompt":true,"tui":"fullscreen","theme":"dark"}` + "\n"

	t.Run("missing files creates .claude.json with voiceRequestsWhileLocked true", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), ".claude")
		out, err := runFirstRunScript(t, dir)
		if err != nil {
			t.Fatalf("firstRunScript failed: %v\n%s", err, out)
		}
		raw, err := os.ReadFile(filepath.Join(dir, ".claude.json"))
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("invalid JSON: %v\n%s", err, raw)
		}
		if doc["voiceRequestsWhileLocked"] != true {
			t.Errorf("voiceRequestsWhileLocked = %v, want true", doc["voiceRequestsWhileLocked"])
		}
		if doc["hasCompletedOnboarding"] != true {
			t.Errorf("hasCompletedOnboarding = %v, want true", doc["hasCompletedOnboarding"])
		}
	})

	t.Run("existing file missing voiceRequestsWhileLocked gets true and preserves other keys", func(t *testing.T) {
		dir := t.TempDir()
		configPath := filepath.Join(dir, ".claude.json")
		initial := `{"hasCompletedOnboarding":true,"lastOnboardingVersion":"1.2.3","remoteDialogSeen":true,` +
			`"fullscreenUpsellSeenCount":1,"passesUpsellSeenCount":2,"hasSeenAutoModeEntryWarning":true,` +
			`"hasSeenTasksHint":true,"projects":{"/workspace":{"hasTrustDialogAccepted":true,"allowedTools":["Bash"]}},"customKey":"keep"}`
		if err := os.WriteFile(configPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(fullSettings), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := runFirstRunScript(t, dir)
		if err != nil {
			t.Fatalf("firstRunScript failed: %v\n%s", err, out)
		}
		raw, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if doc["voiceRequestsWhileLocked"] != true {
			t.Errorf("voiceRequestsWhileLocked = %v, want true", doc["voiceRequestsWhileLocked"])
		}
		if doc["customKey"] != "keep" || doc["lastOnboardingVersion"] != "1.2.3" {
			t.Errorf("other keys changed: %v", doc)
		}
		projects := doc["projects"].(map[string]any)
		ws := projects["/workspace"].(map[string]any)
		if tools, ok := ws["allowedTools"].([]any); !ok || len(tools) != 1 || tools[0] != "Bash" {
			t.Errorf("nested /workspace keys changed: %v", ws)
		}
	})

	t.Run("explicit null voiceRequestsWhileLocked is set to true", func(t *testing.T) {
		dir := t.TempDir()
		configPath := filepath.Join(dir, ".claude.json")
		initial := `{"hasCompletedOnboarding":true,"lastOnboardingVersion":"1.2.3","remoteDialogSeen":true,` +
			`"fullscreenUpsellSeenCount":3,"passesUpsellSeenCount":3,"hasSeenAutoModeEntryWarning":true,` +
			`"hasSeenTasksHint":true,"voiceRequestsWhileLocked":null,"projects":{"/workspace":{"hasTrustDialogAccepted":true}},"customKey":"keep"}`
		if err := os.WriteFile(configPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(fullSettings), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := runFirstRunScript(t, dir)
		if err != nil {
			t.Fatalf("firstRunScript failed: %v\n%s", err, out)
		}
		raw, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if doc["voiceRequestsWhileLocked"] != true {
			t.Errorf("voiceRequestsWhileLocked = %v, want true", doc["voiceRequestsWhileLocked"])
		}
		if doc["customKey"] != "keep" {
			t.Errorf("customKey = %v, want keep", doc["customKey"])
		}
	})

	t.Run("explicit false voiceRequestsWhileLocked alone leaves file untouched", func(t *testing.T) {
		dir := t.TempDir()
		configPath := filepath.Join(dir, ".claude.json")
		initial := `{"hasCompletedOnboarding":true,"lastOnboardingVersion":"1.2.3","remoteDialogSeen":true,` +
			`"fullscreenUpsellSeenCount":3,"passesUpsellSeenCount":3,"hasSeenAutoModeEntryWarning":true,` +
			`"hasSeenTasksHint":true,"voiceRequestsWhileLocked":false,"projects":{"/workspace":{"hasTrustDialogAccepted":true}},"customKey":"keep"}`
		if err := os.WriteFile(configPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(fullSettings), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := runFirstRunScript(t, dir)
		if err != nil {
			t.Fatalf("firstRunScript failed: %v\n%s", err, out)
		}
		raw, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != initial {
			t.Errorf("file was modified:\ngot:  %s\nwant: %s", raw, initial)
		}
	})

	t.Run("explicit false voiceRequestsWhileLocked stays false while force-true flags flip to true", func(t *testing.T) {
		dir := t.TempDir()
		configPath := filepath.Join(dir, ".claude.json")
		initial := `{"hasCompletedOnboarding":false,"lastOnboardingVersion":"1.2.3","remoteDialogSeen":false,` +
			`"fullscreenUpsellSeenCount":3,"passesUpsellSeenCount":3,"hasSeenAutoModeEntryWarning":true,` +
			`"hasSeenTasksHint":true,"voiceRequestsWhileLocked":false,"projects":{"/workspace":{"hasTrustDialogAccepted":false}},"customKey":"keep"}`
		if err := os.WriteFile(configPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(fullSettings), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := runFirstRunScript(t, dir)
		if err != nil {
			t.Fatalf("firstRunScript failed: %v\n%s", err, out)
		}
		raw, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if doc["voiceRequestsWhileLocked"] != false {
			t.Errorf("voiceRequestsWhileLocked = %v, want false", doc["voiceRequestsWhileLocked"])
		}
		if doc["hasCompletedOnboarding"] != true || doc["remoteDialogSeen"] != true {
			t.Errorf("force-true flags were not flipped to true: %v", doc)
		}
		ws := doc["projects"].(map[string]any)["/workspace"].(map[string]any)
		if ws["hasTrustDialogAccepted"] != true {
			t.Errorf("hasTrustDialogAccepted = %v, want true", ws["hasTrustDialogAccepted"])
		}
		if doc["customKey"] != "keep" {
			t.Errorf("customKey = %v, want keep", doc["customKey"])
		}
	})

	t.Run("corrupt JSON is left untouched and exits non-zero", func(t *testing.T) {
		dir := t.TempDir()
		configPath := filepath.Join(dir, ".claude.json")
		corrupt := `{"hasCompletedOnboarding":`
		if err := os.WriteFile(configPath, []byte(corrupt), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(fullSettings), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := runFirstRunScript(t, dir)
		if err == nil {
			t.Fatalf("expected non-zero exit for corrupt JSON, got success:\n%s", out)
		}
		raw, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != corrupt {
			t.Errorf("corrupt file was modified:\ngot:  %q\nwant: %q", raw, corrupt)
		}
	})
}
