// Package computer is a sandboxed computer for an agent: a shell (gbash) over mounted directories, with the tools of
// an MCP server as commands and as a Python package, jq and sqlite3, and python3 running as WebAssembly. Nothing in it
// reaches the network or the host, except through those tools and mounts.
package computer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Lakeshore-Labs/computer/files"
	"github.com/Lakeshore-Labs/computer/tools"
	"github.com/Lakeshore-Labs/computer/wasm"
	"github.com/Lakeshore-Labs/gbash"
	"github.com/Lakeshore-Labs/gbash/commands"
	"github.com/Lakeshore-Labs/gbash/contrib/awk"
	"github.com/Lakeshore-Labs/gbash/contrib/htmltomarkdown"
	"github.com/Lakeshore-Labs/gbash/contrib/jq"
	"github.com/Lakeshore-Labs/gbash/contrib/sqlite3"
	"github.com/Lakeshore-Labs/gbash/contrib/yq"
	gbfs "github.com/Lakeshore-Labs/gbash/fs"
	"github.com/Lakeshore-Labs/gbash/policy"
	"github.com/Lakeshore-Labs/gbash/shell/syntax"
	"github.com/spf13/afero"
	"github.com/tetratelabs/wazero/experimental"
)

// A Mount is a directory the shell and every program see at the path Guest: the filesystem FS, which can be
// anything that implements afero.Fs, or, when FS is nil, the host directory Host (see files.Dir).
type Mount = wasm.Dir

// Config is what one computer is made of. Only Mounts is needed for a working shell.
type Config struct {
	Mounts   []Mount
	WorkDir  string             // where a command starts; a mount, or a directory in one
	User     string             // whose computer it is: $USER, $LOGNAME, $HOME as /home/<user>, and what whoami, id and logname name; gbash's own default, and $HOME WorkDir, when empty
	Hostname string             // the computer's name: what hostname and uname -n print, and $HOSTNAME; gbash's own default when empty
	Group    string             // the user's group: $GROUP, and what id and a file's listing name; gbash's own default when empty
	Commands []commands.Command // commands beyond the shell's own
	Tools    []tools.Source     // the MCP servers whose tools become commands and the Python package `tools`
	Python   *Python            // python3; nil for none
	// Options are further gbash options, applied last: gbash.WithHTTPAccess or WithNetwork for curl, which the
	// computer otherwise lacks, WithLimitOverrides, WithTracing, WithPolicy.
	Options []gbash.Option
}

// Python is a wasi-python, compiled once and shared by every computer of the process.
type Python struct {
	dir string // the unpacked release: python.wasm, lib/python315.zip and mpl-data/
	// ready is closed when module and err are set. Compiling the 110 MB binary takes about 30 seconds without a
	// cache, so it runs while the computer is already in use, and only a python3 waits for it.
	ready  chan struct{}
	module *wasm.Module
	err    error
}

const (
	pythonExe  = "/usr/local/bin/python.wasm" // the program's name, as wasi-python's runner gives it
	pythonLib  = "/usr/local/lib"             // where wasi-python looks for python315.zip
	pythonMpl  = pythonLib + "/python315.zip/matplotlib/mpl-data"
	pythonSite = "/usr/lib/python-tools"      // where the generated package is mounted
	pythonMore = pythonLib + "/site-packages" // packages beside the release's zip, such as Flask in the embedded one
	// pythonStartCode runs before every program. wasi-python runs in isolated mode, without site and without a
	// working directory, so it moves to the shell's working directory, puts the script's directory (or the working
	// directory) and the tools package on the path, and runs the program's arguments as wasi-python's runner does.
	// wasi-python's time.sleep waits for an absolute time, which wazero does not support; select waits for a
	// relative one. matplotlib is imported already, in the image every run starts from, so what it reads on import
	// from the run's own environment and directory is read here: a matplotlibrc, and MPLBACKEND.
	pythonStartCode = `import os, sys, time, select, linecache, _reactor
linecache._interactive_cache.clear()
time.sleep = lambda secs: select.select([], [], [], secs)
try:
    os.chdir(os.environ.get("PYCWD", "/"))
except OSError:
    pass
mpl = sys.modules.get("matplotlib")
if mpl is not None:
    try:
        rc = mpl.matplotlib_fname()
        if os.path.dirname(rc) != mpl.get_data_path():
            mpl.rc_file(rc)
        if os.environ.get("MPLBACKEND"):
            mpl.use(os.environ["MPLBACKEND"])
    except Exception as e:
        print("matplotlib:", e, file=sys.stderr)
args, i = sys.argv[1:], 0
while i < len(args) and args[i].startswith("-") and args[i] not in ("-", "-c", "-m"):
    i += 2 if args[i] == "-X" else 1
if i < len(args) and not args[i].startswith("-"):
    args[i] = os.path.abspath(args[i])
    sys.path.insert(0, os.path.dirname(args[i]))
else:
    sys.path.insert(0, os.getcwd())
sys.path += ["` + pythonSite + `", "` + pythonMore + `"]
sys.exit(_reactor.run(["` + pythonExe + `", *args], dict(os.environ)))
`
	// pythonPrepareCode is run once, and every python3 starts from the memory it leaves: these modules are imported
	// already, at no cost to a program, and one that does not use them pays nothing for them either. matplotlib
	// builds its list of fonts on import, which then needs a writable MPLCONFIGDIR, the one every run is given.
	// A module is here only when what it reads on import is the same for every run: not the tools package, which
	// is each computer's own.
	// Flask is imported too when the release has it, as the embedded one does: a web app's request (see
	// WebHandler) is a run, and importing Flask is most of a second.
	pythonPrepareCode = `import sys, numpy, pandas, matplotlib, matplotlib.pyplot
sys.path.append("` + pythonMore + `")
try:
    import flask
except ImportError:
    pass
`
	pythonConfigDir = "/tmp/.matplotlib"
)

// LoadPython reads the wasi-python release unpacked in dir, laid out as EmbeddedPython unpacks it:
// python.wasm, lib/python315.zip, mpl-data/, matplotlib's data, and, when it has more packages than the zip's,
// lib/site-packages/, and starts compiling it; the
// first python3 waits for the compile, and fails with its error. p's Binary is read from the file, its host call
// is answered by the computer's tools, and a zero MemoryPages is 8192 (512 MiB); its other fields are the caller's.
func LoadPython(ctx context.Context, dir string, p wasm.Program) (*Python, error) {
	var err error
	if p.Binary, err = os.ReadFile(filepath.Join(dir, "python.wasm")); err != nil {
		return nil, err
	}
	p.Host = tools.Host
	// wasi-python's C++ (pybind11, matplotlib, scipy) throws WebAssembly exceptions.
	p.Features |= experimental.CoreFeaturesExceptionHandling
	if p.MemoryPages == 0 {
		p.MemoryPages = 8192
	}
	// The image depends on the binary and on the standard library the code imports from, which a file's size and
	// time name well enough for a release that is unpacked once and not changed.
	zip, err := os.Stat(filepath.Join(dir, "lib", "python315.zip"))
	if err != nil {
		return nil, err
	}
	p.Prepare = &wasm.Preparation{
		Code: pythonPrepareCode,
		Key:  fmt.Sprintf("python315.zip %d %d", zip.Size(), zip.ModTime().UnixNano()),
		Run: wasm.Run{
			Args: []string{pythonExe},
			Env:  map[string]string{"MPLCONFIGDIR": pythonConfigDir},
			Dirs: []wasm.Dir{
				{Guest: pythonLib, Host: filepath.Join(dir, "lib"), ReadOnly: true},
				{Guest: pythonMpl, Host: filepath.Join(dir, "mpl-data"), ReadOnly: true},
				{Guest: "/tmp", FS: afero.NewMemMapFs()},
			},
		},
	}
	py := &Python{dir: dir, ready: make(chan struct{})}
	go func() {
		defer close(py.ready)
		py.module, py.err = wasm.Compile(context.WithoutCancel(ctx), p)
	}()
	return py, nil
}

// pythonStart is pythonStartCode as a program for -c. It runs in a namespace of its own, so the program's
// __main__ is untouched, and under a file name of its own, so a traceback through it does not show the program's
// -c source. A JSON string is a Python string literal.
var pythonStart = func() string {
	b, _ := json.Marshal(pythonStartCode)
	return "exec(compile(" + string(b) + `, "<computer start>", "exec"), {})`
}()

// A Computer is one agent's computer. Its methods are safe for concurrent use.
type Computer struct {
	cfg  Config
	site string // a host directory: the generated Python package, rewritten when the tools change
	tmp  string // a host directory mounted at /tmp when the caller mounts none, removed by Close
	// mounts is cfg.Mounts as Mounts returns it, published once a change to them has been made, so that Mounts
	// takes no lock (an option of Config.Options, run while the session is made with mu held, may ask for it) and
	// never has a mount that is being checked and may yet be refused.
	mounts atomic.Pointer[[]Mount]

	mu     sync.Mutex
	closed bool // set by Close
	// opened are the host directories among the mounts, opened by New or Mount and closed by Unmount or Close.
	opened  []*files.Root
	listed  [sha256.Size]byte // the tools the session was built from
	listing []tools.Tool      // the same tools, from which Mount and Unmount make the session again
	written [sha256.Size]byte // the tools the Python package was last written from
	session *gbash.Session
	runtime *gbash.Runtime    // the session's, from which an Environment's command is given a session of its own
	policy  policy.Policy     // the session's, by which files decides as the shell does
	calling []string          // the commands that call tools, as the session names them
	modules []string          // the same tools' modules in the Python package, in the same order
	env     map[string]string // the shell's exported variables and working directory after the last Exec
	// workDir is the shell's own working directory, WorkDir as gbash takes it (its /home/agent when WorkDir is
	// empty), from which a command's relative working directory is taken.
	workDir string
}

// New makes a computer. Close it to free what it holds on the host.
func New(cfg Config) (_ *Computer, err error) {
	c := &Computer{cfg: cfg}
	defer func() { // what was made before an error is removed
		if err != nil {
			err = errors.Join(err, c.Close())
		}
	}()
	if c.site, err = os.MkdirTemp("", "computer-python"); err != nil {
		return nil, err
	}
	c.cfg.Mounts = slices.Clone(cfg.Mounts)
	for i, m := range c.cfg.Mounts {
		c.cfg.Mounts[i].Guest = cleanGuest(m.Guest)
	}
	if !slices.ContainsFunc(c.cfg.Mounts, func(m Mount) bool { return m.Guest == "/tmp" }) {
		if c.tmp, err = os.MkdirTemp("", "computer-tmp"); err != nil {
			return nil, err
		}
		c.cfg.Mounts = append(c.cfg.Mounts, Mount{Guest: "/tmp", Host: c.tmp})
	}
	if cfg.Python != nil {
		c.cfg.Mounts = append(c.cfg.Mounts, Mount{Guest: pythonLib, Host: filepath.Join(cfg.Python.dir, "lib"), ReadOnly: true},
			Mount{Guest: pythonSite, Host: c.site, ReadOnly: true})
	}
	// Each host directory is opened once, so that the shell and every program are given the one filesystem.
	for i, m := range c.cfg.Mounts {
		if m.FS != nil {
			continue
		}
		dir, err := files.Dir(m.Host)
		if err != nil {
			return nil, err
		}
		c.cfg.Mounts[i].FS, c.opened = dir, append(c.opened, dir)
	}
	for i, m := range c.cfg.Mounts {
		if slices.ContainsFunc(c.cfg.Mounts[:i], func(o Mount) bool { return o.Guest == m.Guest }) {
			return nil, fmt.Errorf("computer: two mounts at %s", m.Guest)
		}
		if err := onAFolder(m, c.cfg.Mounts); err != nil {
			return nil, err
		}
	}
	c.workDir = gbfs.Clean(gbash.MountableFileSystem(gbash.MountableFileSystemOptions{WorkingDir: c.cfg.WorkDir}).WorkingDir)
	c.publish()
	return c, nil
}

// publish makes the mounts as they are now those Mounts returns, once a change to them has been made. The slice
// is never changed in place: a change makes a new one.
func (c *Computer) publish() {
	mounts := c.cfg.Mounts
	c.mounts.Store(&mounts)
}

// cleanGuest is a mount's guest path as gbash cleans a mount point: gbash trims and cleans the path it is given,
// so the path is trimmed and cleaned until that changes nothing, as "/d /" is "/d " cleaned and "/d" trimmed.
func cleanGuest(guest string) string {
	for {
		cleaned := path.Clean("/" + strings.TrimSpace(guest))
		if cleaned == guest {
			return cleaned
		}
		guest = cleaned
	}
}

// onAFolder checks that the mount m, when it is inside another, is on a folder of it, which must be there, as an
// operating system's mount point is: a program lists the outer directory itself, and would not see a mount the
// shell shows.
func onAFolder(m Mount, mounts []Mount) error {
	outer, ok := outerOf(m, mounts)
	if !ok {
		return nil
	}
	if info, err := outer.FS.Stat(strings.TrimPrefix(m.Guest, outer.Guest)); err != nil || !info.IsDir() {
		return fmt.Errorf("computer: the mount %s is inside %s, which has no such folder", m.Guest, outer.Guest)
	}
	return nil
}

// mountOf is the mount name is in: the nearest one around it.
func mountOf(name string, mounts []Mount) (in Mount, ok bool) {
	for _, m := range mounts {
		if (name == m.Guest || strings.HasPrefix(name, m.Guest+"/")) && len(m.Guest) > len(in.Guest) {
			in, ok = m, true
		}
	}
	return in, ok
}

// outerOf is the mount that the mount m is inside.
func outerOf(m Mount, mounts []Mount) (Mount, bool) { return mountOf(path.Dir(m.Guest), mounts) }

// shellMounts is the mounts directly inside the mount at, or inside none when at is empty, as gbash takes them.
// gbash mounts on a folder of a base filesystem and not on one of another mount, so a mount that has mounts inside
// it is their base: gbash's own mount table, once for each mount that holds others.
func shellMounts(mounts []Mount, at string) []gbfs.MountConfig {
	var table []gbfs.MountConfig
	for _, m := range mounts {
		if outer, _ := outerOf(m, mounts); outer.Guest != at {
			continue
		}
		var factory gbfs.Factory = gbfs.FactoryFunc(func(context.Context) (gbfs.FileSystem, error) {
			return &shellFS{fs: m.FS, readOnly: m.ReadOnly, cwd: "/"}, nil
		})
		if inside := shellMounts(mounts, m.Guest); len(inside) > 0 {
			factory = gbfs.Mountable(gbfs.MountableOptions{Base: factory, Mounts: inside})
		}
		table = append(table, gbfs.MountConfig{MountPoint: strings.TrimPrefix(m.Guest, at), Factory: factory})
	}
	return table
}

// Mounts is every directory the computer mounts, the caller's and its own, as the last Mount or Unmount that was
// made left them. A host directory among them is a *files.Root the computer opened and closes: given to Mount
// again as it is, it stays open while either mount has it. A filesystem that wraps one, as afero.NewReadOnlyFs
// does, cannot be seen through, so it must wrap a root the caller opened with files.Dir and closes itself: the
// computer's would be closed under it when the mount it was opened for is unmounted.
func (c *Computer) Mounts() []Mount { return slices.Clone(*c.mounts.Load()) }

// Mount mounts m on the running computer, as a mount given in Config is mounted: its Guest is cleaned as New
// cleans one, a host directory is opened and is closed by Unmount or Close, and it is read-only or writable to the
// shell, the file tools and every program alike. It is there from the next command on, in the shell, the
// Environment, the terminal's prompt and the MCP server, which all use the computer's session: the session is made
// again over the same files, as when the tools change. A command already running keeps the mounts it started with.
//
// A mount at the root, at one of the computer's own (/tmp, which a computer always has, and Python's), where one
// is already, over others, or inside a read-only mount is refused. One inside a writable mount must be on a folder
// that is there, as in New.
func (c *Computer) Mount(m Mount) error {
	m.Guest = cleanGuest(m.Guest)
	refused := func(err error) error { return &fs.PathError{Op: "mount", Path: m.Guest, Err: err} }
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.closed:
		return refused(errClosed)
	case m.Guest == "/":
		return refused(errors.New("the computer's own"))
	}
	// The computer's own mounts are always there, so this refuses them too.
	if slices.ContainsFunc(c.cfg.Mounts, func(o Mount) bool { return o.Guest == m.Guest }) {
		return refused(fs.ErrExist)
	}
	if outer, ok := outerOf(m, c.cfg.Mounts); ok && outer.ReadOnly {
		return refused(fmt.Errorf("inside the read-only mount %s", outer.Guest))
	}
	if slices.ContainsFunc(c.cfg.Mounts, func(o Mount) bool { return strings.HasPrefix(o.Guest, m.Guest+"/") }) {
		return refused(errors.New("other mounts are inside it"))
	}
	var opened *files.Root
	if m.FS == nil {
		dir, err := files.Dir(m.Host)
		if err != nil {
			return refused(err)
		}
		m.FS, opened = dir, dir
	}
	before := c.cfg.Mounts
	c.cfg.Mounts = append(slices.Clone(before), m) // a new slice: a running command's session holds the old one
	err := onAFolder(m, c.cfg.Mounts)
	if err == nil {
		err = c.remake()
	}
	if err != nil {
		c.cfg.Mounts = before
		if opened != nil {
			err = errors.Join(err, opened.Close())
		}
		return err
	}
	if opened != nil {
		c.opened = append(c.opened, opened)
	}
	c.publish()
	return nil
}

// Unmount removes the mount at guest from the running computer, from the next command on, as Mount adds one; a
// command already running keeps it, and a host directory it is reading is closed under it. A host directory that
// New or Mount opened is closed; an FS is the caller's. Unmounting a guest that is not mounted is an error that is
// fs.ErrNotExist, and the computer's own mounts, one with mounts inside it, and the one that holds WorkDir cannot
// be unmounted (syscall.EBUSY). A host directory another mount still is, as one of Mounts given to Mount again,
// stays open until Close; see Mounts for one wrapped.
func (c *Computer) Unmount(guest string) error {
	guest = cleanGuest(guest)
	refused := func(err error) error { return &fs.PathError{Op: "unmount", Path: guest, Err: err} }
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.closed:
		return refused(errClosed)
	case c.own(guest):
		return refused(errors.New("the computer's own"))
	}
	i := slices.IndexFunc(c.cfg.Mounts, func(m Mount) bool { return m.Guest == guest })
	if i < 0 {
		return refused(fs.ErrNotExist)
	}
	// As a busy mount cannot be unmounted: with WorkDir gone, the shell would make it again, in memory, and start
	// every command there.
	if slices.ContainsFunc(c.cfg.Mounts, func(o Mount) bool { return strings.HasPrefix(o.Guest, guest+"/") }) ||
		c.workDir == guest || strings.HasPrefix(c.workDir, guest+"/") {
		return refused(syscall.EBUSY)
	}
	before, m := c.cfg.Mounts, c.cfg.Mounts[i]
	c.cfg.Mounts = slices.Delete(slices.Clone(before), i, i+1)
	if err := c.remake(); err != nil {
		c.cfg.Mounts = before
		return err
	}
	c.publish()
	// A host directory another mount still uses, as one given again as an FS, stays open until Close.
	if dir, ok := m.FS.(*files.Root); ok && !slices.ContainsFunc(c.cfg.Mounts, func(o Mount) bool { other, ok := o.FS.(*files.Root); return ok && other == dir }) {
		if j := slices.Index(c.opened, dir); j >= 0 {
			c.opened = slices.Delete(c.opened, j, j+1)
			return dir.Close()
		}
	}
	return nil
}

// errClosed is what Mount and Unmount return after Close: a host directory opened then would be closed by nothing.
var errClosed = errors.New("the computer is closed")

// own reports whether guest is one of the computer's own mounts.
func (c *Computer) own(guest string) bool {
	return guest == "/tmp" || c.cfg.Python != nil && (guest == pythonLib || guest == pythonSite)
}

// remake makes the session again over the same files with the tools last listed, after the mounts have changed,
// and is called with c.mu held. gbash's mount table could take a mount at its top, but not one inside another
// mount, and the shell's policy and python3's directories are made from the mounts, so the session is made again
// as a whole, as Session makes it when the tools change. Nothing is lost: the shell writes only in mounts. With no
// session yet the first command makes one.
func (c *Computer) remake() error {
	if c.session == nil {
		return nil
	}
	return c.newSession(context.Background(), c.listing)
}

// Close removes what the computer keeps on the host. The caller's mounts are the caller's and stay. After it, Mount
// and Unmount return an error.
func (c *Computer) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	var err error
	for _, dir := range c.opened {
		err = errors.Join(err, dir.Close())
	}
	err = errors.Join(err, os.RemoveAll(c.site))
	if c.tmp != "" {
		err = errors.Join(err, os.RemoveAll(c.tmp))
	}
	return err
}

// Exec runs a script or a command in the computer's shell, with the tools as they are now. A request with no Env
// starts where the last one ended: gbash keeps files between requests, and Exec carries the working directory and
// the exported variables.
func (c *Computer) Exec(ctx context.Context, req *gbash.ExecutionRequest) (*gbash.ExecutionResult, error) {
	s, err := c.Session(ctx)
	if err != nil {
		return nil, err
	}
	carry := req.Env == nil
	if carry {
		r := *req
		c.mu.Lock()
		r.Env = c.env
		if r.WorkDir == "" {
			r.WorkDir = c.env["PWD"] // gbash starts a request in WorkDir, not in the PWD of its environment
		}
		c.mu.Unlock()
		req = &r
	}
	c.mu.Lock()
	workDir := c.workDir
	c.mu.Unlock()
	// A command asked to start in a folder that is gone, as one in a mount since unmounted, runs nothing: the
	// shell would make the folder again, in memory, and run it there. The next one starts in the shell's own.
	if dir, why := gone(ctx, s.FileSystem(), workDir, req.WorkDir); why != "" {
		res := &gbash.ExecutionResult{ExitCode: 1, Stderr: refusal(req, dir, why, "; the next command starts in "+workDir)}
		res.FinalEnv = maps.Clone(req.Env)
		if res.FinalEnv == nil {
			res.FinalEnv = map[string]string{}
		}
		res.FinalEnv["PWD"] = workDir
		if carry {
			c.mu.Lock()
			c.env = res.FinalEnv
			c.mu.Unlock()
		}
		return res, nil
	}
	res, err := s.Exec(ctx, req)
	if carry && res != nil {
		c.mu.Lock()
		c.env = res.FinalEnv
		c.mu.Unlock()
	}
	return res, err
}

// listTimeout is how long the MCP servers have to list their tools before a command runs with the tools it had.
const listTimeout = 5 * time.Second

// Session is the computer's shell session, for its filesystem and for interactive use. The tools are listed on
// every call: when they have changed, the commands and the Python package are made again and the session is a new
// one over the same files. A session kept is a snapshot: Mount and Unmount make a new one, and a command run on
// one kept from before has the mounts it had.
func (c *Computer) Session(ctx context.Context) (*gbash.Session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// ponytail: the tools are listed before every command, so a slow server costs each command up to listTimeout;
	// list once and refresh on the MCP client's tools-changed notification if that cost shows.
	listing, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	listed, err := tools.List(listing, c.cfg.Tools)
	if err != nil {
		if c.session != nil { // a server that stops answering takes its own commands down, not the shell
			return c.session, nil
		}
		return nil, err
	}
	if sum := digest(listed); c.session == nil || sum != c.listed {
		if err := c.newSession(ctx, listed); err != nil {
			return nil, err
		}
		c.listed = sum
	}
	return c.session, nil
}

// newSession makes the session from the mounts and the tools listed, with c.mu held. When it fails, the session
// and what options sets for it are as they were.
func (c *Computer) newSession(ctx context.Context, listed []tools.Tool) (err error) {
	pol, calling, modules, workDir := c.policy, c.calling, c.modules, c.workDir
	defer func() {
		if err != nil {
			c.policy, c.calling, c.modules, c.workDir = pol, calling, modules, workDir
		}
	}()
	opts, err := c.options(listed)
	if err != nil {
		return err
	}
	rt, err := gbash.New(opts...)
	if err != nil {
		return err
	}
	s, err := rt.NewSession(ctx)
	if err != nil {
		return err
	}
	c.session, c.runtime, c.listing = s, rt, listed
	return nil
}

// shellBuiltins are the shell's builtins. gbash keeps its list to itself, so its shell is asked, once.
var shellBuiltins = sync.OnceValue(func() map[string]bool {
	builtins := map[string]bool{}
	rt, err := gbash.New()
	if err != nil {
		return builtins
	}
	res, err := rt.Run(context.Background(), &gbash.ExecutionRequest{Script: "enable -a"})
	if err != nil {
		return builtins
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		if name, ok := strings.CutPrefix(line, "enable "); ok {
			builtins[strings.TrimPrefix(name, "-n ")] = true
		}
	}
	return builtins
})

// digest identifies a listing of the tools, to tell whether it has changed.
func digest(listed []tools.Tool) [sha256.Size]byte {
	b, _ := json.Marshal(listed)
	return sha256.Sum256(b)
}

// ToolCommands are the commands that call tools, as the shell last built names them.
func (c *Computer) ToolCommands() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calling
}

// ToolModules are the modules of the Python package tools, one per command of ToolCommands, in its order.
func (c *Computer) ToolModules() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.modules
}

// Options is the computer as gbash options, with the tools as they are now, for gbash's own front ends: its
// command-line program, its server and its tool for a model.
func (c *Computer) Options(ctx context.Context) ([]gbash.Option, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	listed, err := tools.List(ctx, c.cfg.Tools)
	if err != nil {
		return nil, err
	}
	return c.options(listed)
}

func (c *Computer) options(listed []tools.Tool) ([]gbash.Option, error) {
	registry := gbash.DefaultRegistry()
	// gbash's optional commands, except its python (a subset, and native code) and its nodejs (not yet safe).
	if err := errors.Join(awk.Register(registry), htmltomarkdown.Register(registry), jq.Register(registry), sqlite3.Register(registry), yq.Register(registry)); err != nil {
		return nil, err
	}
	mounts := c.cfg.Mounts
	custom := c.cfg.Commands
	if c.cfg.Python != nil {
		if sum := digest(listed); sum != c.written {
			if err := tools.WritePython(filepath.Join(c.site, "tools"), listed); err != nil {
				return nil, err
			}
			c.written = sum
		}
		custom = append(custom[:len(custom):len(custom)], c.python("python3", mounts), c.python("python", mounts))
	}
	for _, cmd := range custom {
		if err := registry.Register(cmd); err != nil {
			return nil, err
		}
	}
	groups := tools.Groups(listed)
	sorted := slices.Sorted(maps.Keys(groups))
	var names []string // the commands that call tools
	for _, group := range sorted {
		name := tools.Kebab(group)
		if name == "" { // a group whose name has no letter or digit a command can be spelled with
			name = "tools"
		}
		// The shell's command, builtin or keyword, or a group whose name spells the same, keeps the name: the shell
		// would run its own, and the group's command could not be reached.
		for _, taken := registry.Lookup(name); taken || syntax.IsKeyword(name) || shellBuiltins()[name]; _, taken = registry.Lookup(name) {
			name += "-tools"
		}
		if err := registry.Register(tools.Command(name, c.cfg.Tools, groups[group])); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	c.calling, c.modules = names, tools.Modules(sorted)
	writable := []string{"/dev/null"} // gbash's own device, which a redirect to nowhere writes
	for _, m := range mounts {
		if !m.ReadOnly {
			writable = append(writable, m.Guest)
		}
	}
	// Outside the mounts gbash keeps files in memory, where a program run as WebAssembly cannot see them. The
	// shell may write only where every program sees the result.
	writes := readOnlyMounts{policy.NewStatic(&policy.Config{ReadRoots: []string{"/"}, WriteRoots: writable, SymlinkMode: policy.SymlinkDeny, Limits: limits}), mounts}
	opts := []gbash.Option{gbash.WithPolicy(writes), gbash.WithRegistry(registry), gbash.WithBaseEnv(c.baseEnv()), gbash.WithFileSystem(gbash.MountableFileSystem(gbash.MountableFileSystemOptions{Mounts: shellMounts(mounts, ""), WorkingDir: c.cfg.WorkDir}))}
	opts = append(opts, c.cfg.Options...)
	var built gbash.Config // what the embedder's options leave as the policy
	for _, option := range opts {
		_ = option(&built)
	}
	c.policy = built.Policy
	if built.FileSystem.WorkingDir != "" {
		c.workDir = gbfs.Clean(built.FileSystem.WorkingDir)
	}
	return opts, nil
}

// gone is why a command cannot start in dir, taken from workDir as gbash takes it, and the folder it is: no why
// when it is a folder there, or is the shell's own working directory, which the shell makes when it is missing.
func gone(ctx context.Context, fsys gbfs.FileSystem, workDir, dir string) (abs, why string) {
	if dir == "" {
		return workDir, ""
	}
	abs = gbfs.Resolve(workDir, dir)
	if abs == workDir {
		return abs, ""
	}
	info, err := fsys.Stat(ctx, abs)
	switch {
	case err == nil && info.IsDir():
		return abs, ""
	case err == nil:
		return abs, "Not a directory"
	case errors.Is(err, fs.ErrNotExist):
		return abs, "No such file or directory"
	case errors.Is(err, fs.ErrPermission):
		return abs, "Permission denied"
	}
	return abs, err.Error()
}

// refusal is what a command refused as gone is told, written to its Stderr too: the folder and why, as a shell
// says it, and that nothing was run.
func refusal(req *gbash.ExecutionRequest, dir, why, more string) string {
	msg := fmt.Sprintf("bash: %s: %s: the working directory is gone, and nothing was run%s\n", dir, why, more)
	if req.Stderr != nil {
		_, _ = io.WriteString(req.Stderr, msg)
	}
	return msg
}

// readOnlyMounts is the shell's policy, which refuses a change in a read-only mount and says why. A path is in the
// nearest mount around it, so a read-only mount inside a writable one is refused here, where the policy beneath,
// which knows the writable one's root, would allow it.
type readOnlyMounts struct {
	policy.Policy
	mounts []Mount
}

func (p readOnlyMounts) AllowPath(ctx context.Context, action policy.FileAction, target string) error {
	switch action {
	case policy.FileActionWrite, policy.FileActionMkdir, policy.FileActionRemove, policy.FileActionRename:
		if m, _ := mountOf(path.Clean("/"+target), p.mounts); m.ReadOnly {
			return &policy.DeniedError{Subject: fmt.Sprintf("%s %q", action, path.Clean("/"+target)), Reason: "read-only file system"}
		}
	}
	return p.Policy.AllowPath(ctx, action, target)
}

// limits are the shell's, chosen for data work: gbash's defaults stop a command at a file of 8 MiB and a script at
// 10,000 commands or loop iterations, which a CSV export or a loop over its lines passes. A command reads a whole
// file into the host's memory, so the file limit is also what one command may hold. Limits left at zero keep gbash's
// defaults, among them 1 MiB of captured output, which is what a model can be shown. An embedder changes any of
// them with gbash.WithLimitOverrides in Config.Options.
var limits = policy.Limits{MaxFileBytes: 256 << 20, MaxCommandCount: 1_000_000, MaxLoopIterations: 1_000_000}

// About is what an agent is told about this computer, given the commands that call tools and their modules in
// Python, as ToolCommands and ToolModules name them.
func (c *Computer) About(toolCommands, toolModules []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You work on a computer through a shell. Your files are under %s.", c.cfg.WorkDir)
	var opts gbash.Config // what the embedder's options make of the shell, to see whether curl has a network
	for _, option := range c.cfg.Options {
		_ = option(&opts)
	}
	switch {
	case opts.Network != nil && len(opts.Network.AllowedURLPrefixes) > 0:
		fmt.Fprintf(&b, " curl can fetch only URLs that start with %s.", strings.Join(opts.Network.AllowedURLPrefixes, ", "))
	case opts.Network == nil && opts.NetworkClient == nil:
		b.WriteString(" There is no network.")
	}
	b.WriteString("\n")
	b.WriteString("The shell has the usual commands, and also: jq, yq, awk, sqlite3")
	for _, command := range c.cfg.Commands {
		b.WriteString(", " + command.Name())
	}
	b.WriteString(".")
	if c.cfg.Python != nil {
		b.WriteString(" python3 has numpy, pandas, scipy, scikit-learn, statsmodels, matplotlib, seaborn, Pillow, lxml, openpyxl, xlsxwriter, python-docx, python-pptx, pypdf, pdfplumber and reportlab; it has no network, threads or subprocesses.")
	}
	if len(toolCommands) > 0 {
		fmt.Fprintf(&b, "\nThese commands call tools: %s. Run one with --help to see its tools, and `<command> <tool> --help` for a tool's arguments. A tool prints its result as text or JSON.", strings.Join(toolCommands, ", "))
		if c.cfg.Python != nil {
			fmt.Fprintf(&b, " In Python the same tools are the package tools, with a module per command, in the same order: %s. Import one as `from tools import %s`, then help(%s).", strings.Join(toolModules, ", "), toolModules[0], toolModules[0])
		}
	}
	b.WriteString("\nWhen data is to be filtered, counted, combined or stored, pipe it or process it in a script; do not copy data into a command by hand, and do not print large results.")
	return b.String()
}

// python is CPython as the command name.
func (c *Computer) python(name string, mounts []Mount) commands.Command {
	return commands.DefineCommand(name, func(ctx context.Context, inv *commands.Invocation) error {
		env := map[string]string{}
		for k, v := range inv.Env {
			env[k] = v
		}
		// matplotlib keeps its font list in a writable directory; /tmp outlives the run.
		env["PYCWD"], env["MPLCONFIGDIR"] = inv.Cwd, pythonConfigDir
		stdin := inv.Stdin
		if stdin == nil {
			stdin = strings.NewReader("")
		}
		py := c.cfg.Python
		select {
		case <-py.ready:
		case <-ctx.Done():
			return commands.Exitf(inv, 124, "%s: %v", name, ctx.Err())
		}
		if py.err != nil {
			return commands.Exitf(inv, 70, "%s: %v", name, py.err)
		}
		code, err := py.module.Run(tools.With(ctx, c.cfg.Tools, inv.FS), wasm.Run{
			Args: append([]string{pythonExe, "-c", pythonStart}, inv.Args...), Env: env,
			Stdin: stdin, Stdout: inv.Stdout, Stderr: inv.Stderr,
			// matplotlib's data is mounted inside the zip at pythonLib, which wazero allows and the shell's own
			// mounts do not, so only Python sees it.
			Dirs: append(mounts[:len(mounts):len(mounts)], Mount{Guest: pythonMpl, Host: filepath.Join(c.cfg.Python.dir, "mpl-data"), ReadOnly: true}),
		})
		if err != nil {
			return commands.Exitf(inv, code, "%s: %v", name, err)
		}
		if code != 0 {
			return &commands.ExitError{Code: code}
		}
		return nil
	})
}

// baseEnv is every shell's starting environment: its home, and its user, group and name when the computer has them. A
// user's home is /home/<user>, as on Unix; with no user it is WorkDir.
func (c *Computer) baseEnv() map[string]string {
	env := map[string]string{"HOME": c.cfg.WorkDir}
	if c.cfg.Hostname != "" {
		env["GBASH_UNAME_NODENAME"] = c.cfg.Hostname
	}
	if c.cfg.Group != "" {
		env["GROUP"] = c.cfg.Group
	}
	if c.cfg.User != "" {
		env["USER"], env["LOGNAME"], env["HOME"] = c.cfg.User, c.cfg.User, "/home/"+c.cfg.User
	}
	return env
}
