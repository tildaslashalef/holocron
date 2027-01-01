package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTraceBill(t *testing.T) {
	tr := &Trace{}
	tr.Bill("parallel", Bill{1, 1000})
	tr.Bill("parallel", Bill{2, 2000})
	tr.Bill("brave", Bill{1, 5000})
	if b := tr.Billed(); b["parallel"] != (Bill{3, 3000}) || tr.Cost() != 8000 {
		t.Errorf("billed %v cost %d", b, tr.Cost())
	}
	var nilTrace *Trace
	nilTrace.Bill("x", Bill{1, 1})
	if nilTrace.Cost() != 0 || nilTrace.Claim() {
		t.Error("a nil trace")
	}
}

func TestKeys(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good")
	os.WriteFile(good, []byte("  sk-123\n"), 0o600)
	if k, err := ReadKey("parallel", good); err != nil || k != "sk-123" {
		t.Errorf("good: %q %v", k, err)
	}
	open := filepath.Join(dir, "open")
	os.WriteFile(open, []byte("sk-123\n"), 0o644)
	if _, err := ReadKey("parallel", open); err == nil || !strings.Contains(err.Error(), "readable by others") {
		t.Errorf("open: %v", err)
	}
	two := filepath.Join(dir, "two")
	os.WriteFile(two, []byte("a\nb\n"), 0o600)
	if _, err := ReadKey("parallel", two); err == nil || strings.Contains(err.Error(), "a") && strings.Contains(err.Error(), "b\n") {
		t.Errorf("two lines: %v", err)
	}
	if _, err := ReadKey("parallel", filepath.Join(dir, "missing")); err == nil {
		t.Error("missing")
	}

	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	os.WriteFile(filepath.Join(dir, "brave-key"), []byte("k"), 0o400)
	if KeyFile("brave", "") != filepath.Join(dir, "brave-key") || KeyFile("parallel", "") != "" || KeyFile("parallel", "/x") != "/x" {
		t.Error("KeyFile")
	}
	// systemd delivers a credential 0440 in a directory only the service
	// opens: its group may read it there, others never.
	cred := filepath.Join(dir, "parallel-key")
	os.WriteFile(cred, []byte("sk-cred\n"), 0o440)
	if k, err := ReadKey("parallel", cred); err != nil || k != "sk-cred" {
		t.Errorf("credential 0440: %q %v", k, err)
	}
	os.Chmod(cred, 0o444)
	if _, err := ReadKey("parallel", cred); err == nil {
		t.Error("a credential others can read")
	}
	// The same mode outside the directory is refused.
	outside := filepath.Join(t.TempDir(), "k")
	os.WriteFile(outside, []byte("sk\n"), 0o440)
	if _, err := ReadKey("parallel", outside); err == nil {
		t.Error("0440 outside the credentials directory")
	}
}
