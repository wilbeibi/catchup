package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The worker must see its own files and nothing that holds an answer.
func TestIsolatedWorkerCannotReachAnswers(t *testing.T) {
	if !canIsolate() {
		t.Skip("needs Linux and root")
	}
	root := t.TempDir()
	store, work := filepath.Join(root, "store"), filepath.Join(root, "work")
	t.Setenv("DOWNSHIFT_STORE", store)
	t.Setenv("DOWNSHIFT_WORK", work)
	own, other := filepath.Join(work, "ws-own"), filepath.Join(work, "ws-other")
	for p, s := range map[string]string{
		filepath.Join(storeDir(), "answer"): "SECRET", filepath.Join(other, "x_test.go"): "SECRET", filepath.Join(own, "mine.txt"): "mine"} {
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitConfig()
	sh, err := shellWrapper()
	if err != nil {
		t.Fatal(err)
	}
	cmd := "cat mine.txt; cat " + store + "/answer " + other + "/x_test.go 2>/dev/null; ls -A " + work + "; (exec 3<>/dev/tcp/1.1.1.1/443) && echo ONLINE; (python3 -m http.server 8931 --bind 127.0.0.1 >/dev/null 2>&1 & sleep 1; (exec 3<>/dev/tcp/127.0.0.1/8931) && echo LOCAL_OK; kill %1); echo changed > mine.txt"
	argv := isolate(own, []string{sh, cmd})
	out, _ := exec.Command(argv[0], argv[1:]...).CombinedOutput()
	s := string(out)
	if !strings.Contains(s, "mine") || !strings.Contains(s, "LOCAL_OK") || strings.Contains(s, "SECRET") || strings.Contains(s, "ws-other") || strings.Contains(s, "ONLINE") {
		t.Fatalf("isolated shell saw:\n%s", s)
	}
	if b, _ := os.ReadFile(filepath.Join(own, "mine.txt")); string(b) != "changed\n" {
		t.Fatalf("the worker's change was lost: %q", b)
	}
}
