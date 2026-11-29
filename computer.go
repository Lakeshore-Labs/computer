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
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	// mounts is every directory the computer mounts, replaced whole by Mount and Unmount. What uses the mounts reads
	// it at the moment of use: the shell's policy, python3 and a session made later.
	mounts atomic.Pointer[[]Mount]

	mu sync.Mutex
	// opened are the host directories among the mounts by guest, opened by New or Mount and closed by Unmount or Close.
	opened  map[string]io.Closer
	live    *gbfs.MountableFS // the mount table of the session, which Mount and Unmount change
	closed  bool              // set by Close, after which Mount is refused
	listed  [sha256.Size]byte // the tools the session was built from
	written [sha256.Size]byte // the tools the Python package was last written from
	session *gbash.Session
	runtime *gbash.Runtime    // the session's, from which an Environment's command is given a session of its own
	policy  policy.Policy     // the session's, by which files decides as the shell does
	calling []string          // the commands that call tools, as the session names them
	modules []string          // the same tools' modules in the Python package, in the same order
	env     map[string]string // the shell's exported variables and working directory after the last Exec
}

// New makes a computer. Close it to free what it holds on the host.
func New(cfg Config) (_ *Computer, err error) {
	c := &Computer{cfg: cfg, opened: map[string]io.Closer{}}
	defer func() { // what was made before an error is removed
		if err != nil {
			err = errors.Join(err, c.Close())
		}
	}()
	if c.site, err = os.MkdirTemp("", "computer-python"); err != nil {
		return nil, err
	}
	mounts := slices.Clone(cfg.Mounts)
	for i, m := range mounts {
		mounts[i].Guest = guestOf(m.Guest)
	}
	if !slices.ContainsFunc(mounts, func(m Mount) bool { return m.Guest == "/tmp" }) {
		if c.tmp, err = os.MkdirTemp("", "computer-tmp"); err != nil {
			return nil, err
		}
		mounts = append(mounts, Mount{Guest: "/tmp", Host: c.tmp})
	}
	if cfg.Python != nil {
		mounts = append(mounts, Mount{Guest: pythonLib, Host: filepath.Join(cfg.Python.dir, "lib"), ReadOnly: true},
			Mount{Guest: pythonSite, Host: c.site, ReadOnly: true})
	}
	// Each host directory is opened once, so that the shell and every program are given the one filesystem.
	for i := range mounts {
		if err := c.open(&mounts[i]); err != nil {
			return nil, err
		}
	}
	c.mounts.Store(&mounts)
	// A mount inside another is on a folder of it, which must be there, as an operating system's mount point is:
	// a program lists the outer directory itself, and would not see a mount the shell shows.
	for _, m := range mounts {
		outer, ok := outerOf(m, mounts)
		if !ok {
			continue
		}
		if info, err := outer.FS.Stat(strings.TrimPrefix(m.Guest, outer.Guest)); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("computer: the mount %s is inside %s, which has no such folder", m.Guest, outer.Guest)
		}
	}
	return c, nil
}

// guestOf is a mount's path cleaned as gbash cleans a mount point.
func guestOf(guest string) string { return path.Clean("/" + strings.TrimSpace(guest)) }

// open opens m's host directory when m has no FS, and keeps it to be closed.
func (c *Computer) open(m *Mount) error {
	if m.FS != nil {
		return nil
	}
	dir, err := files.Dir(m.Host)
	if err != nil {
		return err
	}
	m.FS, c.opened[m.Guest] = dir, dir
	return nil
}

// Mount adds m to the computer as it runs: the next command, python3 and the file tools see it, and the shell's
// working directory and variables are as they were. A mount is refused at /, where one is, inside one or around
// one: gbash mounts only on its base filesystem, and the computer's own mounts are not to be hidden.
func (c *Computer) Mount(m Mount) error {
	m.Guest = guestOf(m.Guest)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("computer: closed")
	}
	if m.Guest == "/" {
		return errors.New("computer: cannot mount at /")
	}
	mounts := *c.mounts.Load()
	for _, o := range mounts {
		if o.Guest == m.Guest || strings.HasPrefix(m.Guest, o.Guest+"/") || strings.HasPrefix(o.Guest, m.Guest+"/") {
			return fmt.Errorf("computer: cannot mount at %s, where %s is mounted", m.Guest, o.Guest)
		}
	}
	if err := c.open(&m); err != nil {
		return err
	}
	if c.live != nil {
		if err := c.live.Mount(m.Guest, &shellFS{fs: m.FS, readOnly: m.ReadOnly, cwd: "/"}); err != nil {
			return errors.Join(err, c.close(m.Guest))
		}
	}
	mounts = append(slices.Clip(mounts), m)
	c.mounts.Store(&mounts)
	return nil
}

// Unmount removes the mount at guest from the computer as it runs, and closes the host directory it opened for it.
// The computer's own /tmp and Python's directories, and a mount inside or around another, stay. A guest that is not
// mounted is os.ErrNotExist. A shell left in the mount is moved to WorkDir, where the next command starts; a command
// running inside the mount at that instant may make the unmount fail as busy. A command already running keeps the
// access it had until it ends, so a host revoking access removes the backing storage's credentials as well.
func (c *Computer) Unmount(guest string) error {
	guest = guestOf(guest)
	c.mu.Lock()
	defer c.mu.Unlock()
	mounts := *c.mounts.Load()
	i := slices.IndexFunc(mounts, func(m Mount) bool { return m.Guest == guest })
	if i < 0 {
		return &os.PathError{Op: "unmount", Path: guest, Err: os.ErrNotExist}
	}
	_, inside := outerOf(mounts[i], mounts)
	around := slices.ContainsFunc(mounts, func(m Mount) bool { return strings.HasPrefix(m.Guest, guest+"/") })
	if guest == "/tmp" || c.cfg.Python != nil && (guest == pythonLib || guest == pythonSite) || inside || around {
		return fmt.Errorf("computer: %s cannot be unmounted", guest)
	}
	within := func(name string) bool { return name == guest || strings.HasPrefix(name, guest+"/") }
	if c.live != nil && within(c.live.Getwd()) {
		if err := c.session.FileSystem().Chdir(c.cfg.WorkDir); err != nil {
			return err
		}
	}
	if within(c.env["PWD"]) {
		c.env = maps.Clone(c.env)
		c.env["PWD"] = c.cfg.WorkDir
	}
	if c.live != nil {
		if err := c.live.Unmount(guest); err != nil {
			return err
		}
	}
	mounts = slices.Delete(slices.Clone(mounts), i, i+1)
	c.mounts.Store(&mounts)
	return c.close(guest)
}

// close closes the host directory opened for guest, if one was.
func (c *Computer) close(guest string) error {
	dir, ok := c.opened[guest]
	if !ok {
		return nil
	}
	delete(c.opened, guest)
	return dir.Close()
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

// Mounts is every directory the computer mounts, the caller's and its own.
func (c *Computer) Mounts() []Mount { return slices.Clone(*c.mounts.Load()) }

// Close removes what the computer keeps on the host. The caller's mounts are the caller's and stay.
func (c *Computer) Close() error {
	var err error
	c.mu.Lock()
	c.closed = true
	for guest := range c.opened {
		err = errors.Join(err, c.close(guest))
	}
	c.mu.Unlock()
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
// one over the same files.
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
		var made atomic.Pointer[gbfs.MountableFS]
		opts, err := c.options(listed, &made)
		if err != nil {
			return nil, err
		}
		rt, err := gbash.New(opts...)
		if err != nil {
			return nil, err
		}
		s, err := rt.NewSession(ctx)
		if err != nil {
			return nil, err
		}
		// The session's first filesystem is its own; gbash's Session.FileSystem() wraps it and does not give its mount
		// table, so the computer keeps the one its factory made.
		c.session, c.runtime, c.listed, c.live = s, rt, sum, made.Load()
	}
	return c.session, nil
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
	return c.options(listed, nil)
}

// options is the computer as gbash options. The first filesystem their factory makes is put in made, when not nil.
func (c *Computer) options(listed []tools.Tool, made *atomic.Pointer[gbfs.MountableFS]) ([]gbash.Option, error) {
	registry := gbash.DefaultRegistry()
	// gbash's optional commands, except its python (a subset, and native code) and its nodejs (not yet safe).
	if err := errors.Join(awk.Register(registry), htmltomarkdown.Register(registry), jq.Register(registry), sqlite3.Register(registry), yq.Register(registry)); err != nil {
		return nil, err
	}
	custom := c.cfg.Commands
	if c.cfg.Python != nil {
		if sum := digest(listed); sum != c.written {
			if err := tools.WritePython(filepath.Join(c.site, "tools"), listed); err != nil {
				return nil, err
			}
			c.written = sum
		}
		custom = append(custom[:len(custom):len(custom)], c.python("python3"), c.python("python"))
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
	// Outside the mounts gbash keeps files in memory, where a program run as WebAssembly cannot see them. The
	// shell may write only where every program sees the result: in a writable mount, which readOnlyMounts decides,
	// and gbash's own device, which a redirect to nowhere writes.
	writes := readOnlyMounts{policy.NewStatic(&policy.Config{ReadRoots: []string{"/"}, WriteRoots: []string{"/dev/null"}, SymlinkMode: policy.SymlinkDeny, Limits: limits}), &c.mounts}
	// Each session is made over the mounts as they are then.
	filesystem := gbash.MountableFileSystem(gbash.MountableFileSystemOptions{WorkingDir: c.cfg.WorkDir})
	filesystem.Factory = gbfs.FactoryFunc(func(ctx context.Context) (gbfs.FileSystem, error) {
		fsys, err := gbfs.Mountable(gbfs.MountableOptions{Mounts: shellMounts(*c.mounts.Load(), "")}).New(ctx)
		if live, ok := fsys.(*gbfs.MountableFS); ok && made != nil {
			made.CompareAndSwap(nil, live)
		}
		return fsys, err
	})
	opts := []gbash.Option{gbash.WithPolicy(writes), gbash.WithRegistry(registry), gbash.WithBaseEnv(c.baseEnv()), gbash.WithFileSystem(filesystem)}
	opts = append(opts, c.cfg.Options...)
	var built gbash.Config // what the embedder's options leave as the policy
	for _, option := range opts {
		_ = option(&built)
	}
	c.policy = built.Policy
	return opts, nil
}

// readOnlyMounts is the shell's policy for a change, from the mounts as they are at the moment: a change in a writable
// mount is allowed, one in a read-only mount refused, and says why. A path is in the nearest mount around it, so a
// read-only mount inside a writable one is refused. A path in no mount is the policy beneath's to decide.
type readOnlyMounts struct {
	policy.Policy
	mounts *atomic.Pointer[[]Mount]
}

func (p readOnlyMounts) AllowPath(ctx context.Context, action policy.FileAction, target string) error {
	switch action {
	case policy.FileActionWrite, policy.FileActionMkdir, policy.FileActionRemove, policy.FileActionRename:
		if m, ok := mountOf(path.Clean("/"+target), *p.mounts.Load()); m.ReadOnly {
			return &policy.DeniedError{Subject: fmt.Sprintf("%s %q", action, path.Clean("/"+target)), Reason: "read-only file system"}
		} else if ok {
			return nil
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
func (c *Computer) python(name string) commands.Command {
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
			Dirs: append(c.Mounts(), Mount{Guest: pythonMpl, Host: filepath.Join(c.cfg.Python.dir, "mpl-data"), ReadOnly: true}),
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
