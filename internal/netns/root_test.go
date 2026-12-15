package netns

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// In the namespace, / and /tmp belong to its root, the machine's entries are all still there as
// they were, and the private /tmp only holds what the supervisor needs from the host's. The test
// changes the root, so it only does so in a throwaway namespace, like the links' test.
func TestTheNamespaceOwnsItsRoot(t *testing.T) {
	if os.Getenv(freshNamespace) == "" {
		if out, err := exec.Command("unshare", "-rmn", "true").CombinedOutput(); err != nil {
			t.Skipf("no user, mount and network namespace to write in (%v: %s)", err, out)
		}
		child := exec.Command("unshare", "-rmn", os.Args[0], "-test.run=^TestTheNamespaceOwnsItsRoot$", "-test.v")
		child.Env = append(os.Environ(), freshNamespace+"=1")
		if out, err := child.CombinedOutput(); err != nil {
			t.Fatalf("in the fresh namespace: %v\n%s", err, out)
		}
		return
	}
	requireFreshNamespace(t)

	ctlDir, err := os.MkdirTemp("", "dsvs-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctlDir, "ctl"), []byte("here"), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd, _ := os.Getwd()
	before := kinds(t, "/")

	if err := ownRoot(ctlDir); err != nil {
		t.Fatal(err)
	}

	for _, dir := range []string{"/", "/tmp"} {
		if owner := ownerOf(t, dir); owner != 0 {
			t.Errorf("%s belongs to %d, not to the namespace's root", dir, owner)
		}
	}
	if after := kinds(t, "/"); len(after) != len(before) {
		t.Errorf("entries of / = %v, want those of the machine %v", after, before)
	} else {
		for name, kind := range before {
			if after[name] != kind {
				t.Errorf("/%s is %v, was %v", name, after[name], kind)
			}
		}
	}
	if here, _ := os.Getwd(); here != cwd {
		t.Errorf("working directory = %s, was %s", here, cwd)
	}
	if data, err := os.ReadFile(filepath.Join(ctlDir, "ctl")); string(data) != "here" {
		t.Errorf("the control directory is lost: %q, %v", data, err)
	}
	want := map[string]bool{filepath.Base(ctlDir): true}
	if _, err := os.Stat(x11Sockets); err == nil {
		want[filepath.Base(x11Sockets)] = true
	}
	if got := kinds(t, "/tmp"); len(got) != len(want) {
		t.Errorf("/tmp holds %v, want only %v", got, want)
	}
}

func kinds(t *testing.T, dir string) map[string]fs.FileMode {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]fs.FileMode{}
	for _, entry := range entries {
		out[entry.Name()] = entry.Type()
	}
	return out
}

func ownerOf(t *testing.T, path string) uint32 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Uid
}
