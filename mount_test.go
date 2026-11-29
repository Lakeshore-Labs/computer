package computer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/afero"
)

// drive is a filesystem in memory with the file a.txt, which holds "a".
func drive(t *testing.T) afero.Fs {
	t.Helper()
	fsys := afero.NewMemMapFs()
	if err := afero.WriteFile(fsys, "/a.txt", []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	return fsys
}

// A mount added to a computer that has already run a command is listed and read at the next one, by the shell,
// by Python and by the file tools, and is among Mounts.
func TestAMountAddedToARunningComputerIsSeenAtTheNextCommand(t *testing.T) {
	c := newComputer(t, Config{Python: python(t)})
	run(t, c, "ls /")
	if err := c.Mount(Mount{Guest: " /mnt/drive/ ", FS: drive(t)}); err != nil {
		t.Fatal(err)
	}
	if got := run(t, c, "ls /mnt/drive && cat /mnt/drive/a.txt"); got != "a.txt\na" {
		t.Errorf("the shell saw %q", got)
	}
	if got := run(t, c, `python3 -c "print(open('/mnt/drive/a.txt').read())"`); got != "a" {
		t.Errorf("python saw %q", got)
	}
	if got, err := c.Environment().Read(context.Background(), "/mnt/drive/a.txt", 0, -1); err != nil || string(got) != "a" {
		t.Errorf("the file tools read %q, %v", got, err)
	}
	if !slices.ContainsFunc(c.Mounts(), func(m Mount) bool { return m.Guest == "/mnt/drive" }) {
		t.Errorf("Mounts has no /mnt/drive: %v", c.Mounts())
	}
}

// A read-only mount added at run time refuses a write in the words a read-only mount given in Config is refused
// in, by the shell, the file tools and python3, and a writable one takes a write, which lands in its filesystem.
func TestAMountAddedAtRunTimeIsReadOnlyOrWritableAsAMountInConfigIs(t *testing.T) {
	const write = "echo x > /mnt/ro/new.txt"
	given := newComputer(t, Config{Mounts: []Mount{{Guest: "/mnt/ro", FS: drive(t), ReadOnly: true}}})
	want := exec(t, given, write, 0)

	c := newComputer(t, Config{Python: python(t)})
	run(t, c, "ls /")
	rw := drive(t)
	if err := errors.Join(c.Mount(Mount{Guest: "/mnt/ro", FS: drive(t), ReadOnly: true}), c.Mount(Mount{Guest: "/mnt/rw", FS: rw})); err != nil {
		t.Fatal(err)
	}
	got := exec(t, c, write, 0)
	if got.ExitCode == 0 || got.ExitCode != want.ExitCode || got.Stderr != want.Stderr || !refusedAsReadOnly(got.Stderr) {
		t.Errorf("the write was told exit %d %q, not exit %d %q", got.ExitCode, got.Stderr, want.ExitCode, want.Stderr)
	}
	ctx, env := context.Background(), c.Environment()
	if got, err := env.Read(ctx, "/mnt/ro/a.txt", 0, -1); err != nil || string(got) != "a" {
		t.Errorf("the file tools read %q, %v", got, err)
	}
	if err := env.Write(ctx, "/mnt/ro/a.txt", []byte("x"), false); !errors.Is(err, os.ErrPermission) {
		t.Errorf("the file tools' write: %v", err)
	}
	if got := run(t, c, `python3 -c "
try:
    open('/mnt/ro/a.txt', 'w')
    print('written')
except OSError as e:
    print(e.strerror)
"`); got != "Read-only file system" {
		t.Errorf("python3's write was told %q", got)
	}
	run(t, c, "echo x > /mnt/rw/new.txt")
	if content, err := afero.ReadFile(rw, "/new.txt"); err != nil || string(content) != "x\n" {
		t.Errorf("the writable mount holds %q, %v", content, err)
	}
}

// An unmounted path is gone at the next command, the computer's other files are as they were, and the host
// directory it was is left on the host and closed.
func TestAnUnmountedPathIsGoneAtTheNextCommand(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := newComputer(t, Config{Python: python(t), Mounts: []Mount{{Guest: "/mnt/drive", Host: dir}}})
	run(t, c, "echo kept > /home/user/kept.txt && cat /mnt/drive/a.txt")
	i := slices.IndexFunc(c.Mounts(), func(m Mount) bool { return m.Guest == "/mnt/drive" })
	opened := c.Mounts()[i].FS
	if err := c.Unmount("/mnt/drive/"); err != nil {
		t.Fatal(err)
	}
	if res := exec(t, c, "cat /mnt/drive/a.txt", 0); res.ExitCode == 0 {
		t.Errorf("the unmounted file was read: %q", res.Stdout)
	}
	if res := exec(t, c, `python3 -c "print(open('/mnt/drive/a.txt').read())"`, 0); res.ExitCode == 0 {
		t.Errorf("python3 read the unmounted file: %q", res.Stdout)
	}
	if got, err := c.Environment().Read(context.Background(), "/mnt/drive/a.txt", 0, -1); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file tools read the unmounted file: %q, %v", got, err)
	}
	if got := run(t, c, "cat /home/user/kept.txt"); got != "kept" {
		t.Errorf("the other files hold %q", got)
	}
	if slices.ContainsFunc(c.Mounts(), func(m Mount) bool { return m.Guest == "/mnt/drive" }) {
		t.Errorf("Mounts still has /mnt/drive: %v", c.Mounts())
	}
	if _, err := os.Stat(filepath.Join(dir, "a.txt")); err != nil {
		t.Errorf("the host directory changed: %v", err)
	}
	if _, err := opened.Stat("/a.txt"); err == nil {
		t.Error("the host directory is still open")
	}
}

// Unmounting what is not mounted is os.ErrNotExist; a mount where one is, at the root, on the computer's own /tmp
// or inside a read-only mount is refused, as is unmounting /tmp.
func TestAMountOrUnmountThatCannotBeIsRefused(t *testing.T) {
	ro := drive(t)
	if err := ro.Mkdir("/inside", 0o755); err != nil {
		t.Fatal(err)
	}
	c := newComputer(t, Config{Mounts: []Mount{{Guest: "/ro", FS: ro, ReadOnly: true}}})
	if err := c.Unmount("/mnt/none"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unmounting what is not mounted: %v", err)
	}
	for _, guest := range []string{"/home/user", "/home/user/", "/", "", "/tmp", " /tmp/ ", "/ro/inside"} {
		if err := c.Mount(Mount{Guest: guest, FS: afero.NewMemMapFs()}); err == nil {
			t.Errorf("a mount at %q was made", guest)
		}
	}
	if err := c.Unmount("/tmp"); err == nil {
		t.Error("/tmp was unmounted")
	}
	if got := len(c.Mounts()); got != 3 {
		t.Errorf("the computer has %d mounts, not 3: %v", got, c.Mounts())
	}
}

// A mount added before the tools change is there in the session the new tools are made into.
func TestAMountAddedIsKeptWhenTheToolsChange(t *testing.T) {
	var server *mcp.Server
	c := newComputer(t, Config{Tools: testTools(t, func(s *mcp.Server) { server = s; listNotes(s) })})
	run(t, c, "notes list-notes")
	if err := c.Mount(Mount{Guest: "/mnt/drive", FS: drive(t)}); err != nil {
		t.Fatal(err)
	}
	mcp.AddTool(server, &mcp.Tool{Name: "tasks_count", Description: "Count the tasks."},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, map[string]int, error) {
			return nil, map[string]int{"count": 7}, nil
		})
	if got := run(t, c, "tasks count | jq .count && cat /mnt/drive/a.txt"); got != "7\na" {
		t.Errorf("got %q", got)
	}
}

// After Close a computer takes no mount and gives none up: a host directory opened then would be closed by nothing.
func TestAClosedComputerRefusesMountAndUnmount(t *testing.T) {
	c := newComputer(t, Config{Mounts: []Mount{{Guest: "/mnt/drive", FS: drive(t)}}})
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Mount(Mount{Guest: "/mnt/host", Host: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Errorf("a mount after Close: %v", err)
	}
	if err := c.Unmount("/mnt/drive"); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Errorf("an unmount after Close: %v", err)
	}
}
