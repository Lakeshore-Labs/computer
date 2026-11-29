package computer

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Lakeshore-Labs/gbash"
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

// hooked is a filesystem that calls on once, the first time name is opened or described: a moment inside an
// operation, at which a test changes the computer.
type hooked struct {
	afero.Fs
	name string
	once sync.Once
	on   func()
}

func (h *hooked) hit(name string) {
	if path.Clean("/"+name) == h.name {
		h.once.Do(h.on)
	}
}

func (h *hooked) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	h.hit(name)
	return h.Fs.OpenFile(name, flag, perm)
}

func (h *hooked) Open(name string) (afero.File, error) { h.hit(name); return h.Fs.Open(name) }

func (h *hooked) Stat(name string) (os.FileInfo, error) { h.hit(name); return h.Fs.Stat(name) }

// memWith is a filesystem in memory holding the one file name, with content.
func memWith(t *testing.T, name, content string) afero.Fs {
	t.Helper()
	fsys := afero.NewMemMapFs()
	if err := afero.WriteFile(fsys, name, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return fsys
}

// Two mounts at one guest, however spelt, are refused: Unmount would take one away and leave the other there.
func TestNewRefusesTwoMountsAtOneGuest(t *testing.T) {
	c, err := New(Config{Mounts: []Mount{{Guest: "/mnt/d", FS: drive(t)}, {Guest: " /mnt/d/ ", FS: drive(t)}}, WorkDir: "/"})
	if err == nil {
		_ = c.Close()
		t.Fatal("New made a computer with two mounts at /mnt/d")
	}
	if !strings.Contains(err.Error(), "/mnt/d") {
		t.Errorf("the error does not name the guest: %v", err)
	}
}

// A guest is cleaned as gbash cleans a mount point, which trims spaces again after cleaning, so the computer's
// mount, the shell's and Unmount's are at one path.
func TestAGuestIsCleanedAsGbashCleansIt(t *testing.T) {
	c := newComputer(t, Config{Mounts: []Mount{{Guest: "/mnt/d /", FS: drive(t)}}})
	if got := run(t, c, "cat /mnt/d/a.txt"); got != "a" {
		t.Errorf("the shell read %q", got)
	}
	if !slices.ContainsFunc(c.Mounts(), func(m Mount) bool { return m.Guest == "/mnt/d" }) {
		t.Errorf("Mounts has no /mnt/d: %v", c.Mounts())
	}
	if err := c.Unmount("/mnt/d"); err != nil {
		t.Errorf("unmounting /mnt/d: %v", err)
	}
	if err := c.Mount(Mount{Guest: "/mnt/e", FS: drive(t)}); err != nil {
		t.Fatal(err)
	}
	if err := c.Mount(Mount{Guest: "/mnt/e /", FS: drive(t)}); err == nil {
		t.Error("a second mount at /mnt/e, spelt \"/mnt/e /\", was made")
	}
}

// A host directory that another mount still uses is left open when one of its mounts is unmounted.
func TestUnmountKeepsARootAnotherMountUses(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := newComputer(t, Config{Mounts: []Mount{{Guest: "/mnt/a", Host: dir}}})
	i := slices.IndexFunc(c.Mounts(), func(m Mount) bool { return m.Guest == "/mnt/a" })
	if err := c.Mount(Mount{Guest: "/mnt/b", FS: c.Mounts()[i].FS}); err != nil {
		t.Fatal(err)
	}
	if err := c.Unmount("/mnt/b"); err != nil {
		t.Fatal(err)
	}
	if res := exec(t, c, "cat /mnt/a/a.txt", 0); res.ExitCode != 0 {
		t.Errorf("/mnt/a, still mounted, cannot be read: %q", res.Stderr)
	}
}

// A command asked to start in a folder that is gone, as one in a mount since unmounted, runs nothing and says
// which folder is gone, as a shell says it, and the folder is not made again, so the mount's path is not listed.
// The command after it starts in WorkDir, as the refusal says.
func TestACommandInAGoneFolderRunsNothing(t *testing.T) {
	c := newComputer(t, Config{})
	run(t, c, "echo kept > notes.tmp")
	kept := func() bool { return exec(t, c, "cat /home/user/notes.tmp", 0).Stdout == "kept\n" }
	d := drive(t)
	if err := d.Mkdir("/x", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := c.Mount(Mount{Guest: "/mnt/drive", FS: d}); err != nil {
		t.Fatal(err)
	}
	run(t, c, "cd /mnt/drive/x")
	if err := c.Unmount("/mnt/drive"); err != nil {
		t.Fatal(err)
	}
	res := exec(t, c, "rm -f *.tmp", 0)
	if res.ExitCode == 0 || !strings.Contains(res.Stderr, "/mnt/drive/x: No such file or directory") {
		t.Errorf("a command in the gone folder was told exit %d %q", res.ExitCode, res.Stderr)
	}
	if !kept() {
		t.Error("the command ran elsewhere: notes.tmp is gone")
	}
	if res := exec(t, c, "pwd; ls /mnt", 0); res.Stdout != "/home/user\n" || res.ExitCode == 0 {
		t.Errorf("the command after it was told exit %d %q", res.ExitCode, res.Stdout)
	}
	// The terminal's prompt asks for its own working directory, absolute, relative to WorkDir, or a file.
	for dir, want := range map[string]string{"/mnt/drive/x": "/mnt/drive/x: No such file or directory", "gone": "/home/user/gone: No such file or directory", "notes.tmp": "/home/user/notes.tmp: Not a directory"} {
		res, err := c.Exec(context.Background(), &gbash.ExecutionRequest{Script: "rm -f *.tmp", WorkDir: dir, Env: map[string]string{}})
		if err != nil {
			t.Fatal(err)
		}
		if res.ExitCode == 0 || !strings.Contains(res.Stderr, want) {
			t.Errorf("a command asked to start in %q was told exit %d %q", dir, res.ExitCode, res.Stderr)
		}
	}
	if !kept() {
		t.Error("a command asked to start in a gone folder ran elsewhere: notes.tmp is gone")
	}
}

// A relative working directory is taken from the shell's own, which is gbash's /home/agent when WorkDir is empty.
func TestARelativeWorkingDirectoryIsTakenFromTheShells(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "project"), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := New(Config{Mounts: []Mount{{Guest: "/home/agent", Host: home}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	res, err := c.Exec(context.Background(), &gbash.ExecutionRequest{Script: "pwd", WorkDir: "project"})
	if err != nil || res.Stdout != "/home/agent/project\n" {
		t.Errorf("a command asked to start in project: %v, exit %d %q %q", err, res.ExitCode, res.Stdout, res.Stderr)
	}
}

// The mount that holds WorkDir cannot be unmounted, as a busy mount cannot: the shell would make WorkDir again,
// in memory, and start every command in it.
func TestTheMountHoldingWorkDirCannotBeUnmounted(t *testing.T) {
	c, err := New(Config{Mounts: []Mount{{Guest: "/mnt/drive", FS: drive(t)}}, WorkDir: "/mnt/drive/"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	run(t, c, "true")
	if err := c.Unmount("/mnt/drive"); !errors.Is(err, syscall.EBUSY) {
		t.Errorf("unmounting the mount that holds WorkDir: %v", err)
	}
	if got := run(t, c, "pwd; cat a.txt"); got != "/mnt/drive\na" {
		t.Errorf("the next command was told %q", got)
	}
}

// Mounts has a mount only once it is made: one that is refused is never among them, even while it is checked.
func TestMountsHasOnlyAMountThatWasMade(t *testing.T) {
	c := newComputer(t, Config{})
	run(t, c, "true")
	var seen []Mount
	outer := &hooked{Fs: afero.NewMemMapFs(), name: "/missing"}
	outer.on = func() { seen = c.Mounts() }
	if err := c.Mount(Mount{Guest: "/mnt/outer", FS: outer}); err != nil {
		t.Fatal(err)
	}
	if err := c.Mount(Mount{Guest: "/mnt/outer/missing", FS: drive(t)}); err == nil {
		t.Fatal("a mount on a folder that is not there was made")
	}
	if seen == nil {
		t.Fatal("the folder was not looked for")
	}
	if slices.ContainsFunc(seen, func(m Mount) bool { return m.Guest == "/mnt/outer/missing" }) {
		t.Errorf("Mounts had the mount while it was checked: %v", seen)
	}
}

// An option given in Config may ask the computer for its mounts while a session is made from it.
func TestAnOptionMayCallMounts(t *testing.T) {
	var c *Computer
	asked := func(*gbash.Config) error {
		if c != nil {
			_ = c.Mounts()
		}
		return nil
	}
	c, err := New(Config{Mounts: []Mount{{Guest: "/home/user", Host: t.TempDir()}}, WorkDir: "/home/user", Options: []gbash.Option{asked}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _, _ = c.Session(context.Background()) }()
	select {
	case <-done:
		_ = c.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("Session did not return: an option that calls Mounts waits on the computer forever")
	}
}
