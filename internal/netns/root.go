package netns

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// x11Sockets is where an X server listens, whatever TMPDIR says: the session's terminal interface
// copies through it, and so does any app that opens a window.
const x11Sockets = "/tmp/.X11-unix"

// ownRoot gives the namespace a root that belongs to it, and a /tmp of its own: the package's
// documentation says why. The control directory comes back into that /tmp, since it is how the
// supervisor talks to its gatekeeper, and so do the X11 sockets.
func ownRoot(ctlDir string) error {
	// What is mounted from here must not propagate up to the host, and pivot_root refuses a shared
	// root.
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("private root: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	root := filepath.Join(ctlDir, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		return err
	}
	if err := unix.Mount("tmpfs", root, "tmpfs", 0, "mode=0755"); err != nil {
		return fmt.Errorf("tmpfs root: %w", err)
	}
	// Binding a folder that holds the new root, as the control directory does, must not copy the
	// root into itself.
	if err := unix.Mount("", root, "", unix.MS_UNBINDABLE, ""); err != nil {
		return err
	}

	entries, err := os.ReadDir("/")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := mirror(root, "/"+entry.Name()); err != nil {
			return err
		}
	}
	for _, kept := range []string{x11Sockets, ctlDir} {
		if err := bindDir(kept, filepath.Join(root, kept), 0); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	if err := pivot(root); err != nil {
		return err
	}
	return os.Chdir(cwd)
}

// mirror brings one entry of the machine's root into the new one: a link as a link, a folder or a
// file bound with everything mounted below it, and /tmp as a tmpfs of its own.
func mirror(root, host string) error {
	inside := filepath.Join(root, host)
	if host == "/tmp" {
		if err := os.Mkdir(inside, 0o755); err != nil {
			return err
		}
		return unix.Mount("tmpfs", inside, "tmpfs", 0, "mode=1777")
	}
	info, err := os.Lstat(host)
	if err != nil {
		return err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(host)
		if err != nil {
			return err
		}
		return os.Symlink(target, inside)
	case info.IsDir():
		return bindDir(host, inside, unix.AT_RECURSIVE)
	default:
		if err := os.WriteFile(inside, nil, 0o644); err != nil {
			return err
		}
		return bind(host, inside, 0)
	}
}

func bindDir(source, target string, flags uint) error {
	if _, err := os.Lstat(source); err != nil {
		return err
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	return bind(source, target, flags)
}

// bind copies the mount where source lies onto target. Through open_tree rather than mount: a bind by
// mount(2) triggers an automount that has expired, such as systemd's /efi, and the kernel refuses
// one triggered from the namespace. Copied without triggering it, the automount stays as the host
// has it.
func bind(source, target string, flags uint) error {
	tree, err := unix.OpenTree(unix.AT_FDCWD, source, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_NO_AUTOMOUNT|flags)
	if err != nil {
		return fmt.Errorf("binding %s: %w", source, err)
	}
	defer unix.Close(tree)
	if err := unix.MoveMount(tree, "", unix.AT_FDCWD, target, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
		return fmt.Errorf("binding %s: %w", source, err)
	}
	return nil
}

// pivot makes root the namespace's / and lets go of the old one, which nothing reaches any more.
// pivot_root on the same folder stacks the old root over the new one: it is the one unmounted.
func pivot(root string) error {
	if err := unix.Chdir(root); err != nil {
		return err
	}
	if err := unix.PivotRoot(".", "."); err != nil {
		return fmt.Errorf("pivot_root: %w", err)
	}
	if err := unix.Unmount(".", unix.MNT_DETACH); err != nil {
		return fmt.Errorf("letting go of the old root: %w", err)
	}
	return unix.Chdir("/")
}
