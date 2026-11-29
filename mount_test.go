package computer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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
// by Python and by the file tools, and is among Mounts. The shell is the same one: its working directory and
// variables are as they were. A mount added before the first command is there at it.
func TestAMountAddedToARunningComputerIsSeenAtTheNextCommand(t *testing.T) {
	c := newComputer(t, Config{Python: python(t)})
	if err := c.Mount(Mount{Guest: "/mnt/early", FS: drive(t)}); err != nil {
		t.Fatal(err)
	}
	run(t, c, "mkdir -p /home/user/sub && cd /home/user/sub && export KEPT=yes && cat /mnt/early/a.txt")
	before, err := c.Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Mount(Mount{Guest: " /mnt/drive/ ", FS: drive(t)}); err != nil {
		t.Fatal(err)
	}
	if after, err := c.Session(context.Background()); err != nil || after != before {
		t.Errorf("the session was made again: %v", err)
	}
	if got := run(t, c, "pwd && echo $KEPT && ls /mnt/drive && cat /mnt/drive/a.txt"); got != "/home/user/sub\nyes\na.txt\na" {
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
// in, by the shell, the file tools and python3, and a writable one takes their writes, which land in its filesystem.
func TestAMountAddedAtRunTimeIsReadOnlyOrWritableAsAMountInConfigIs(t *testing.T) {
	const write = "echo x > /mnt/ro/new.txt"
	given := newComputer(t, Config{Mounts: []Mount{{Guest: "/mnt/ro", FS: drive(t), ReadOnly: true}}})
	want := exec(t, given, write, 0)

	c := newComputer(t, Config{Python: python(t)})
	run(t, c, "ls /")
	ro, rw := drive(t), drive(t)
	if err := errors.Join(c.Mount(Mount{Guest: "/mnt/ro", FS: ro, ReadOnly: true}), c.Mount(Mount{Guest: "/mnt/rw", FS: rw})); err != nil {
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
	if content, err := afero.ReadFile(ro, "/a.txt"); err != nil || string(content) != "a" {
		t.Errorf("the read-only mount holds %q, %v", content, err)
	}
	run(t, c, `echo x > /mnt/rw/shell.txt && python3 -c "open('/mnt/rw/python.txt', 'w').write('p')"`)
	if err := env.Write(ctx, "/mnt/rw/tools.txt", []byte("t"), false); err != nil {
		t.Errorf("the file tools' write: %v", err)
	}
	for name, want := range map[string]string{"/shell.txt": "x\n", "/python.txt": "p", "/tools.txt": "t"} {
		if content, err := afero.ReadFile(rw, name); err != nil || string(content) != want {
			t.Errorf("the writable mount's %s holds %q, %v", name, content, err)
		}
	}
}

// An unmounted path is gone at the next command, for the shell, python3 and the file tools; the computer's other
// files are as they were, and the host directory it was is left on the host and closed.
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
	if res := exec(t, c, "echo x > /mnt/drive/b.txt", 0); res.ExitCode == 0 {
		t.Error("the shell wrote where the unmounted mount was")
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

// A mount at /, where one is, inside one or around one is refused, as is unmounting the computer's own /tmp and
// Python's directories; unmounting what is not mounted is os.ErrNotExist. So before the first command and after.
func TestAMountOrUnmountThatCannotBeIsRefused(t *testing.T) {
	ro := drive(t)
	if err := ro.Mkdir("/inside", 0o755); err != nil {
		t.Fatal(err)
	}
	c := newComputer(t, Config{Python: python(t), Mounts: []Mount{{Guest: "/ro", FS: ro, ReadOnly: true}}})
	want := len(c.Mounts())
	for _, started := range []bool{false, true} {
		if started {
			run(t, c, "ls /")
		}
		for _, guest := range []string{"/", "", "/home/user", "/home/user/", "/tmp", " /tmp/ ", "/ro/inside", "/home/user/x", "/home", "/usr/local"} {
			if err := c.Mount(Mount{Guest: guest, FS: afero.NewMemMapFs()}); err == nil {
				t.Errorf("a mount at %q was made (started %v)", guest, started)
			}
		}
		for _, guest := range []string{"/tmp", pythonLib, pythonSite} {
			if err := c.Unmount(guest); err == nil {
				t.Errorf("%s was unmounted (started %v)", guest, started)
			}
		}
		if err := c.Unmount("/mnt/none"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unmounting what is not mounted: %v (started %v)", err, started)
		}
		if got := len(c.Mounts()); got != want {
			t.Errorf("the computer has %d mounts, not %d: %v", got, want, c.Mounts())
		}
	}
	if got := run(t, c, "cat /ro/a.txt && ls /tmp >/dev/null && echo ok"); got != "aok" {
		t.Errorf("the mounts read %q", got)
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

// A drive the shell has moved into is unmounted all the same: the shell is moved to WorkDir, where the next command
// runs, and the drive is gone.
func TestADriveTheShellIsInIsUnmounted(t *testing.T) {
	c := newComputer(t, Config{})
	if err := c.Mount(Mount{Guest: "/mnt/drive", FS: drive(t)}); err != nil {
		t.Fatal(err)
	}
	run(t, c, "cd /mnt/drive")
	if got := run(t, c, "pwd && ls"); got != "/mnt/drive\na.txt" {
		t.Fatalf("the shell is not in the drive: %q", got)
	}
	if err := c.Unmount("/mnt/drive"); err != nil {
		t.Fatal(err)
	}
	if got := run(t, c, "pwd; test -e /mnt/drive/a.txt && echo there || echo gone"); got != "/home/user\ngone" {
		t.Errorf("after the unmount the shell saw %q", got)
	}
}

// After Close a computer takes no mount: a host directory opened then would be closed by nothing.
func TestAClosedComputerRefusesAMount(t *testing.T) {
	c := newComputer(t, Config{})
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Mount(Mount{Guest: "/mnt/drive", Host: t.TempDir()}); err == nil {
		t.Error("a closed computer took a mount")
	}
	if slices.ContainsFunc(c.Mounts(), func(m Mount) bool { return m.Guest == "/mnt/drive" }) {
		t.Errorf("Mounts has /mnt/drive: %v", c.Mounts())
	}
}
