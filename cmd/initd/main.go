package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	gdbus "github.com/godbus/dbus/v5"
	"initd/internal/boot"
	"initd/internal/build"
	"initd/internal/cgroup"
	"initd/internal/dbus"
	"initd/internal/ipc"
	"initd/internal/logging"
	"initd/internal/notify"
	"initd/internal/supervisor"
	"initd/internal/userpaths"

	"math/rand"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var initdVersion = build.String()

// resolveSocketPath applies the non-root fallback: /run/initd.sock is not
// writable by an unprivileged daemon, so it moves to the per-uid runtime dir.
//
// This runs before the daemon is spawned, not just for the running process: the
// detached child recomputes the same address from its own argv and environment,
// so a parent that still believed in /run/initd.sock would wait for readiness on
// a socket that is never created. It has to be the same answer on both sides.
func resolveSocketPath(socketPath string) string {
	if socketPath != "/run/initd.sock" || os.Getuid() == 0 {
		return socketPath
	}
	if _, err := os.Stat("/run"); err != nil {
		return socketPath
	}
	f, err := os.CreateTemp("/run", ".initd-probe-*")
	if err != nil {
		fallback := userpaths.SystemSocketPath()
		if fallback == "/run/initd.sock" {
			fallback = "/tmp/initd.sock"
		}
		logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
			"no permission for %s, falling back to %s", socketPath, fallback)
		return fallback
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return socketPath
}

func main() {
	cfg, err := parseArgs(os.Args[1:])
	if err != nil {
		logging.KernelPrintf(os.Stderr, "initd", os.Getpid(), "%v", err)
		os.Exit(1)
	}
	if cfg.showStatus {
		printStatus(cfg.asJSON)
		return
	}
	if cfg.showPaths {
		printPaths(cfg.asJSON)
		return
	}
	socketPath := resolveSocketPath(cfg.socketPath)
	cfg.socketPath = socketPath
	initMode := cfg.initMode

	// A supervisor must not die with its launching terminal. Ignore hangup
	// in every mode; --daemonize additionally leaves the session entirely.
	signal.Ignore(syscall.SIGHUP)

	// Under memory pressure the OOM killer picks the fattest victim, which
	// is often the supervisor itself on a box whose units log hard. Make
	// the daemon the last resort: best-effort oom_score_adj of -500 so the
	// kernel reaps a runaway child before its supervisor. Read-only /proc
	// (containers) just skips this; supervision never depends on it.
	protectFromOOM()

	if cfg.daemonize && os.Getpid() == 1 {
		logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
			"--daemonize refused under PID 1: the initial parent exit would panic the kernel; run without --daemonize as init")
		os.Exit(1)
	}
	// The handoff marker belongs to this exec only. A nested user manager
	// or login shell must be able to daemonize independently.
	detachedChild := os.Getenv("INITD_DAEMONIZED") == "1"
	os.Unsetenv("INITD_DAEMONIZED")
	if cfg.daemonize && !detachedChild {
		if err := spawnDetached(cfg); err != nil {
			logging.KernelPrintf(os.Stderr, "initd", os.Getpid(), "daemonize: %v", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	// The pid file is written once this process has won the singleton race
	// (see below): writing it here let a losing instance repoint the file at
	// a process that supervises nothing.

	signals := make(chan os.Signal, 16)

	if initMode && os.Getpid() == 1 {
		signal.Notify(signals, syscall.SIGTERM, syscall.SIGCHLD, syscall.SIGPWR)
	} else {
		signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	}

	systemManager := supervisor.NewSystemManager()
	userManager := supervisor.NewUserManager()

	if os.Getpid() == 1 {
		reaper := supervisor.NewProcessReaper()
		reaper.Start()
		systemManager.SetReaper(reaper)
		userManager.SetReaper(reaper)
	}

	if err := systemManager.LoadUnits(); err != nil {
		logging.KernelPrintf(os.Stderr, "initd", os.Getpid(), "failed to load system units: %v", err)
	}
	if err := userManager.LoadUnits(); err != nil {
		logging.KernelPrintf(os.Stderr, "initd", os.Getpid(), "failed to load user units: %v", err)
	}
	// Durable logs are best-effort: a read-only /var/log must not stop
	// supervision, the rings just stay RAM-only.
	if err := systemManager.OpenJournal(); err != nil {
		logging.KernelPrintf(os.Stderr, "initd", os.Getpid(), "system journal unavailable: %v", err)
	}
	if err := userManager.OpenJournal(); err != nil {
		logging.KernelPrintf(os.Stderr, "initd", os.Getpid(), "user journal unavailable: %v", err)
	}

	// One line for the box, not one per unit: whether the kernel can tell this
	// daemon's processes from a stranger's is decided here, once.
	if tree := cgroup.Default(); !tree.Available() {
		logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
			"unit cgroups unavailable (%s); stops fall back to process groups", tree.Reason())
	}

	// Notification sockets are files now, so a crashed daemon can leave them
	// behind. Only files whose owning pid is gone are touched, which keeps a
	// second manager's live sockets safe.
	notify.SweepStale()

	// stopServe is closed by shutdownDaemon. Serve loops check it before
	// rebinding: without this a shutdown that removes the socket file
	// would be undone a second later by the retry loop resurrecting it.
	stopServe := make(chan struct{})
	serveManager := func(path string, mgr *supervisor.Manager, readOnly bool, gid int) {
		backoff := time.Second
		for {
			var err error
			if readOnly {
				err = ipc.ServeReadOnly(path, mgr, gid)
			} else {
				err = ipc.Serve(path, mgr)
			}
			if err != nil {
				select {
				case <-stopServe:
					return
				default:
				}
				// Losing the bound path is not a failure to back off from: the
				// address is still ours and the lock is still held, so Serve
				// rebinds it immediately. Backing off would leave the control
				// plane dark for up to 30s after a stray unlink.
				if ipc.IsSocketPathLost(err) {
					logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
						"control socket %s lost its path; rebinding", path)
					continue
				}
				logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
					"ipc server error on %s: %v (retrying in %s)", path, err, backoff)
				select {
				case <-stopServe:
					return
				case <-time.After(backoff):
				}
				if backoff < 30*time.Second {
					backoff *= 2
				}
				continue
			}
			select {
			case <-stopServe:
				return
			default:
			}
		}
	}

	// Singleton for the user manager: same user logging in many times must
	// not create duplicate daemons/sockets.
	//
	// The flock is the only authority. LOCK_EX|LOCK_NB is released by the
	// kernel the instant its holder dies, so a refused acquisition always
	// means a *live* daemon owns this uid - and that instance has to stand
	// down rather than supervise a second copy of the same units. Probing
	// the socket instead (and deleting it when the probe failed) used to
	// unlink a listening peer's path during a restart, leaving the uid with
	// no reachable supervisor while its units kept running under a daemon
	// nobody could talk to.
	var userLock *os.File
	startUserManager := func(path string, mgr *supervisor.Manager) bool {
		lock, err := userpaths.AcquireUserLock()
		if err != nil {
			logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
				"user daemon already owns %s (%v) - not starting a second supervisor", path, err)
			return false
		}
		userLock = lock
		go serveManager(path, mgr, false, -1)
		return true
	}

	// Singleton for the system manager too — two concurrent `initd --init`
	// invocations (e.g. two logins racing) must not both bind /run/initd.sock.
	var systemLock *os.File
	startSystemManager := func(path string, mgr *supervisor.Manager) bool {
		lock, err := userpaths.AcquireSystemLock()
		if err != nil {
			logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
				"system daemon already owns %s (%v) - not starting a second supervisor", path, err)
			return false
		}
		systemLock = lock
		go serveManager(path, mgr, false, -1)
		return true
	}

	// Which manager owns the requested socket is decided by the socket's
	// identity: binding systemManager at the user socket answered user-scope
	// requests from the system unit dirs while the D-Bus path served user
	// units - one daemon giving two different answers per transport.
	primaryIsUser := primaryIsUserSocket(socketPath)
	primaryServes := false
	if primaryIsUser {
		primaryServes = startUserManager(socketPath, userManager)
	} else {
		primaryServes = startSystemManager(socketPath, systemManager)
	}
	userSocket := userpaths.UserSocketPath()
	setTransportState("unix:primary", transportState{
		Transport: "unix", Scope: "system", Address: socketPath, State: "listening",
	})
	if userSocket != socketPath {
		setTransportState("unix:user", transportState{
			Transport: "unix", Scope: "user", Address: userSocket, State: "listening",
		})
	}
	if !primaryIsUser && userSocket != socketPath {
		// A system daemon also serves its own uid's user socket; losing that
		// race is not fatal - that uid's own daemon keeps running.
		startUserManager(userSocket, userManager)
	}
	if !primaryServes && os.Getpid() != 1 {
		// Another daemon owns the transport this instance was asked to
		// serve. Staying alive would mean a second supervisor plus an idle
		// process that outlives its socket, so hand the uid back to the
		// daemon that already has it. PID 1 must never exit here.
		if userLock != nil {
			_ = userLock.Close()
		}
		if systemLock != nil {
			_ = systemLock.Close()
		}
		logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
			"leaving %s to the daemon that already owns it", socketPath)
		// exitHandedOff is the private signal `--daemonize` uses to tell its
		// launcher that the supervisor the caller asked for is already up;
		// an interactive invocation just exits 0 like any idempotent start.
		if detachedChild {
			os.Exit(exitHandedOff)
		}
		os.Exit(0)
	}
	// The pid file names the daemon a restart script signals, so it is only
	// written once this process has won the singleton race: an instance that
	// is about to exit must not overwrite the live supervisor's pid file.
	if cfg.pidFile != "" {
		if err := writePidFile(cfg.pidFile); err != nil {
			logging.KernelPrintf(os.Stderr, "initd", os.Getpid(), "pid file %s: %v", cfg.pidFile, err)
			if os.Getpid() != 1 {
				os.Exit(1)
			}
		}
	}
	// Hold the locks for the lifetime of the daemon.
	if userLock != nil {
		defer func() {
			_ = userLock.Close()
		}()
	}
	if systemLock != nil {
		defer func() {
			_ = systemLock.Close()
		}()
	}

	// Publish a read-only view of the system manager for the journal group.
	// systemctl and journalctl select it for read verbs when they run
	// unprivileged, so `proxy-ctl log` and `proxy-ctl status` work without
	// sudo. Root keeps the 0600 control socket; this listener refuses every
	// mutating action regardless of uid. A missing group is a deployment gap,
	// not a transient bind error, so say so once and leave the socket dark
	// instead of retrying a bind that can never help.
	if !primaryIsUser && primaryServes && os.Getuid() == 0 {
		if gid, err := readSocketGID(); err != nil {
			logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
				"read-only control socket disabled: %v", err)
		} else {
			go serveManager(userpaths.SystemReadSocketPath(), systemManager, true, gid)
		}
	}

	// Advertise org.freedesktop.systemd1 over D-Bus so that tools which
	// talk to the systemd1 D-Bus interface (e.g. /usr/bin/systemctl in
	// system scope, openclaw's ownership probe) get verifiable answers
	// instead of "Failed to connect to bus: Permission denied". The user
	// (session) bus is always attempted; the system bus is attempted too
	// but is non-fatal: if initd is not root or no system dbus-daemon is
	// reachable, we simply skip it and rely on the user bus instead.
	dbusCtx, stopDBus := context.WithCancel(context.Background())
	installTransportsProvider()
	go startDBusServers(dbusCtx, systemManager, userManager)

	if initMode {
		// System units live under /etc/systemd/system and /usr/lib/systemd/system
		// and require root to start. A non-root daemon must not attempt them:
		// they fail with EACCES and, with Restart=always, spin in a permission
		// denied restart storm that also blocks the user manager's startMu.
		// User units must be started by the per-user manager, not by the
		// system (root) manager. When running as root, only start system
		// units; when running as a user, only start user units. This mirrors
		// systemd's separation of PID 1 (system) and systemd --user.
		isRoot := os.Getuid() == 0

		if os.Getpid() == 1 {
			// full init
			boot.SetupConsole()
			boot.RemountRootRW()
			boot.ApplyHostname()

			if isRoot {
				if err := systemManager.StartEnabledUnits(); err != nil {
					logging.KernelPrintf(os.Stderr, "initd", 1,
						"failed to start enabled system units: %v", err)
				}
			}
			if !isRoot {
				if err := userManager.StartEnabledUnits(); err != nil {
					logging.KernelPrintf(os.Stderr, "initd", 1,
						"failed to start enabled user units: %v", err)
				}
			}

			boot.SpawnVirtualTerminals()
			sendInitdReady()

			for {
				select {
				case sig := <-signals:
					switch sig {
					case syscall.SIGTERM:
						logging.KernelPrintf(os.Stderr, "initd", 1,
							"SIGTERM ignored by init")
					case syscall.SIGPWR:
						logging.KernelPrintf(os.Stderr, "initd", 1,
							"power failure, shutting down")
						boot.Shutdown(systemManager, "poweroff")
					case syscall.SIGCHLD:
						// reaper handles
					}
				}
			}
		} else {
			// init-lite
			logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
				"WARNING: --init requested but PID != 1, running init-lite mode")

			if isRoot {
				if err := systemManager.StartEnabledUnits(); err != nil {
					logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
						"failed to start enabled system units: %v", err)
				}
			} else {
				if err := userManager.StartEnabledUnits(); err != nil {
					logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
						"failed to start enabled user units: %v", err)
				}
			}
			sendInitdReady()

			for {
				select {
				case sig := <-signals:
					switch sig {
					case syscall.SIGTERM, syscall.SIGINT:
						shutdownDaemon(sigName(sig), stopServe, stopDBus, socketPath, userSocket, userLock, systemLock, systemManager, userManager, cfg.pidFile)
					}
				}
			}
		}
	}
	// socket-only mode
	sig := <-signals
	if sig == syscall.SIGTERM || sig == syscall.SIGINT {
		shutdownDaemon(sigName(sig), stopServe, stopDBus, socketPath, userSocket, userLock, systemLock, systemManager, userManager, cfg.pidFile)
	}

}

// primaryIsUserSocket reports whether the daemon's requested socket is the one
// `systemctl --user` connects to. That socket must carry the user manager:
// binding the system manager there made user-scope requests answer from the
// system unit dirs while the D-Bus path answered from user units.
func primaryIsUserSocket(socketPath string) bool {
	return socketPath == userpaths.UserSocketPath()
}

// readSocketGroup is the group whose members may query the system manager
// over the read-only socket.
const readSocketGroup = "systemd-journal"

// readSocketGID resolves readSocketGroup. It is resolved once before the
// listener starts because the group is a deployment fact: a host without it
// gets one clear log line, not a bind retry loop that can never succeed.
func readSocketGID() (int, error) {
	group, err := user.LookupGroup(readSocketGroup)
	if err != nil {
		return 0, err
	}
	gid, err := strconv.Atoi(group.Gid)
	if err != nil {
		return 0, fmt.Errorf("group %s has non-numeric gid %q", group.Name, group.Gid)
	}
	return gid, nil
}

// sigName renders a signal for shutdown logging.
func sigName(sig os.Signal) string {
	if sig == syscall.SIGINT {
		return "SIGINT"
	}
	return "SIGTERM"
}

// stopManagerBounded stops one manager's units but never longer than the
// bound: a replacement daemon (e.g. from install.sh's restart) must not
// hang behind a stuck unit. Per-unit timeouts still apply inside.
func stopManagerBounded(mgr *supervisor.Manager, bound time.Duration) {
	done := make(chan struct{})
	go func() {
		mgr.StopAllUnits()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(bound):
		logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
			"unit shutdown timed out, continuing anyway")
	}
}

// sendInitdReady reports READY=1 to the manager that started this daemon, if
// any (Type=notify units such as systemd's user@.service). Socket-only mode
// never reaches here, and a daemon started outside a manager never had
// NOTIFY_SOCKET set, so both skip the send silently.
func sendInitdReady() {
	if err := notify.Ready(); err != nil {
		logging.KernelPrintf(os.Stderr, "initd", os.Getpid(), "notify: READY: %v", err)
	}
}

// shutdownDaemon performs a clean shutdown: it stops the serve loops first
// (so they can't resurrect the sockets below), stops managed units,
// removes the IPC sockets, pid file and releases the locks, then exits. This
// lets a replacement daemon (e.g. from install.sh's restart) take over without
// a stale socket or lock leaving a split-brain supervisor behind.
func shutdownDaemon(why string, stopServe chan struct{}, stopDBus context.CancelFunc, socketPath, userSocket string, userLock, systemLock *os.File, systemManager, userManager *supervisor.Manager, pidFile string) {
	logging.KernelPrintf(os.Stderr, "initd", os.Getpid(), "received %s, shutting down", why)
	close(stopServe)
	stopDBus()
	stopManagerBounded(userManager, 2*time.Minute)
	stopManagerBounded(systemManager, 2*time.Minute)
	systemManager.CloseJournal()
	userManager.CloseJournal()
	// Stop the listeners before the paths go, so nothing can accept a request
	// this daemon will never answer, and so the identity check below is taken
	// against a socket that is genuinely ours and not mid-rebind. The read
	// socket is only removed when this process bound it (RemoveIfOurs), so a
	// user manager's shutdown cannot hide the system manager's copy.
	socketPaths := []string{userSocket, socketPath, userpaths.SystemReadSocketPath()}
	for _, path := range socketPaths {
		ipc.StopServing(path)
	}
	for _, path := range socketPaths {
		ipc.RemoveIfOurs(path)
	}
	removeOwnPidFile(pidFile)
	if userLock != nil {
		_ = userLock.Close()
	}
	if systemLock != nil {
		_ = systemLock.Close()
	}
	os.Exit(0)
}

// removeOwnPidFile deletes the pid file only when it still points at this
// process, so shutdown never removes a successor's file after a restart race.
func removeOwnPidFile(path string) {
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid == os.Getpid() {
		_ = os.Remove(path)
	}
}

// busLivenessPoll is how often a held bus connection is checked for having gone
// away. Short enough that a restarted bus is re-advertised promptly, long
// enough not to be a busy loop. A variable so the advertise tests can run
// without waiting five seconds per poll.
var busLivenessPoll = 5 * time.Second

// transportState is what a client needs in order to trust (or distrust) a
// route to this daemon without inferring it from a timeout.
type transportState struct {
	Transport string `json:"transport"` // "unix" or "dbus"
	Scope     string `json:"scope"`     // "user" or "system"
	Address   string `json:"address"`
	State     string `json:"state"` // listening | owned | retrying | unavailable
	Detail    string `json:"detail,omitempty"`
	Since     string `json:"since,omitempty"`
}

// statusState is the snapshot `initd --status` prints. Third-party tooling has
// no other supported way to learn whether the manager is reachable: probing and
// interpreting a timeout is what it falls back to today, and a D-Bus client that
// finds no name waits out service_start_timeout (120s) before it finds out.
var statusState = struct {
	mu    sync.Mutex
	items map[string]*transportState
}{items: map[string]*transportState{}}

func setTransportState(key string, st transportState) {
	statusState.mu.Lock()
	defer statusState.mu.Unlock()
	copied := st
	copied.Since = time.Now().Format(time.RFC3339)
	statusState.items[key] = &copied
}

// installTransportsProvider publishes this daemon's transport state to the
// control socket, so `initd --status` can ask the process that actually holds
// the sockets and bus names rather than reporting its own empty view.
func installTransportsProvider() {
	ipc.TransportsProvider = func() []map[string]string {
		states := snapshotTransportState()
		out := make([]map[string]string, 0, len(states))
		for _, s := range states {
			row := map[string]string{
				"transport": s.Transport,
				"scope":     s.Scope,
				"address":   s.Address,
				"state":     s.State,
			}
			if s.Detail != "" {
				row["detail"] = s.Detail
			}
			if s.Since != "" {
				row["since"] = s.Since
			}
			out = append(out, row)
		}
		return out
	}
}

func snapshotTransportState() []transportState {
	statusState.mu.Lock()
	defer statusState.mu.Unlock()
	out := make([]transportState, 0, len(statusState.items))
	for _, v := range statusState.items {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Transport != out[j].Transport {
			return out[i].Transport < out[j].Transport
		}
		return out[i].Scope < out[j].Scope
	})
	return out
}

// advertise keeps one D-Bus name registered for as long as the daemon lives.
//
// Registration is maintained state, not a one-shot event. The session bus is
// often started by something else - profile.d/initd.sh forks dbus-daemon, or a
// session starts without one - so a daemon that loses that race is invisible
// to every D-Bus client from then on. That is not a cosmetic gap: a client
// that finds the name unowned falls back to D-Bus service activation, and the
// activation file's Exec cannot take the name either, so the client blocks
// until service_start_timeout (120s) instead of getting an answer.
//
// So this retries until it succeeds or ctx is cancelled, holds the connection
// rather than discarding it, and re-acquires if the bus goes away underneath
// us. Backoff is capped and jittered so daemons started together do not
// synchronise. Only a change of state is logged, so a bus that never appears
// does not fill the log.
func advertise(ctx context.Context, key, label, scope, address string, register func(context.Context) (*gdbus.Conn, error)) {
	const (
		minBackoff = 100 * time.Millisecond
		maxBackoff = 30 * time.Second
	)
	backoff := minBackoff
	report := func(state, detail string) {
		setTransportState(key, transportState{
			Transport: "dbus", Scope: scope, Address: address,
			State: state, Detail: detail,
		})
	}
	report("retrying", "not registered yet")
	var heldConn *gdbus.Conn
	for {
		if ctx.Err() != nil {
			if heldConn != nil {
				_ = heldConn.Close()
			}
			return
		}
		// Register once, then hold. Re-registering on every liveness poll
		// would call ServeSystemBus/ServeUserBus again on the same manager:
		// every call re-exports the manager properties, requests the name
		// again and appends another unload handler, so one scope unload
		// would emit one signal per poll for the life of the daemon.
		if heldConn == nil {
			conn, err := register(ctx)
			if err == nil {
				heldConn = conn
				logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
					"registered %s", label)
				report("owned", "")
			} else {
				report("retrying", err.Error())
				select {
				case <-ctx.Done():
					return
				case <-time.After(jitter(backoff)):
				}
				if backoff < maxBackoff {
					backoff *= 2
					if backoff > maxBackoff {
						backoff = maxBackoff
					}
				}
				continue
			}
		}
		// Hold the connection. A bus that goes away takes the name with it,
		// so re-acquire rather than pretending it is still ours.
		select {
		case <-ctx.Done():
			_ = heldConn.Close()
			return
		case <-time.After(busLivenessPoll):
			if !dbus.ConnAlive(heldConn) {
				_ = heldConn.Close()
				heldConn = nil
				logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
					"lost %s; re-acquiring", label)
				backoff = minBackoff
				report("retrying", "bus connection lost")
			}
		}
	}
}

// jitter spreads a retry by +/-10% so daemons started together do not all retry
// on the same tick.
func jitter(d time.Duration) time.Duration {
	spread := time.Duration(rand.Int63n(int64(d)/5+1)) - d/10
	if out := d + spread; out > time.Millisecond {
		return out
	}
	return time.Millisecond
}

// startDBusServers advertises org.freedesktop.systemd1 on the D-Bus session bus
// (and, for the root daemon only, on the system bus) so that tools which talk
// to the systemd1 D-Bus interface (e.g. /usr/bin/systemctl in system scope,
// openclaw's ownership probe) get verifiable answers instead of "Failed to
// connect to bus: Permission denied". Neither bus is required: a box with no
// dbus-daemon, or a daemon with no system bus, still supervises over its own
// socket. The user/session bus is the important one, since that is where a
// user's tools look for a user manager.
//
// The system bus is only for root. Without this, two coexisting daemons race
// for org.freedesktop.systemd1 on the system bus each boot; when the
// non-root daemon wins, the system manager can never answer the bus again,
// and system-scope activation goes to the wrong manager.
func startDBusServers(ctx context.Context, systemManager, userManager *supervisor.Manager) {
	// The user (session) bus: initd already owns org.freedesktop.DBus there, so
	// owning org.freedesktop.systemd1 too is what makes `systemctl --user` and
	// third-party tooling answer from initd.
	go advertise(ctx, "dbus:user", "org.freedesktop.systemd1 on the user bus",
		"user", userBusAddress(),
		func(ctx context.Context) (*gdbus.Conn, error) {
			return dbus.ServeUserBus(ctx, userManager)
		})
	// The system bus: lets a system-scope systemctl connect and get a
	// verifiable answer. Non-fatal where there is no system bus; skipped
	// entirely for non-root daemons so they cannot squat the system-wide
	// name away from the system manager.
	if os.Getuid() != 0 {
		logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
			"system bus skipped: only the root daemon advertises org.freedesktop.systemd1 there")
		return
	}
	go advertise(ctx, "dbus:system", "org.freedesktop.systemd1 on the system bus",
		"system", "/var/run/dbus/system_bus_socket",
		func(ctx context.Context) (*gdbus.Conn, error) {
			return dbus.ServeSystemBus(ctx, systemManager, userManager)
		})
}

// userBusAddress is the session bus initd advertises on, for --status. Reported
// rather than derived by the reader, so a client never has to guess it.
func userBusAddress() string {
	if a := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); a != "" {
		return a
	}
	return "unix:path=" + filepath.Join(userpaths.UserRuntimeDir(), "bus")
}

// printStatus reports every route to the running daemon and whether it is live.
//
// This exists because there was no supported way to ask. A client that cannot
// find org.freedesktop.systemd1 on the bus does not learn that the manager is
// unreachable; it falls through to D-Bus service activation and blocks for
// service_start_timeout. Being able to see "user dbus: retrying" turns a
// two-minute stall into an answer.
//
// The state is the daemon's, not ours: this command is a separate process, so
// it asks over the control socket rather than reporting its own (necessarily
// empty) idea of what is running. When no daemon answers, the addresses are
// still resolved locally and reported as unreachable, which is the useful
// answer - it names the socket to look at.
func printStatus(asJSON bool) { printStatusAt(ipcSocketPath(), asJSON) }

func printStatusAt(sock string, asJSON bool) {
	states, daemonPID, reachable := queryTransportsAt(sock)
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]interface{}{
			"daemon_pid": daemonPID,
			"reachable":  reachable,
			"transports": states,
		})
		return
	}
	if reachable {
		fmt.Printf("initd %s (daemon pid %d)\n", build.String(), daemonPID)
	} else {
		fmt.Printf("initd %s - no daemon reachable on %s\n",
			build.String(), userpaths.SystemSocketPath())
	}
	if len(states) == 0 {
		fmt.Println("  no transports advertised")
		return
	}
	for _, s := range states {
		detail := ""
		if s.Detail != "" {
			detail = "  (" + s.Detail + ")"
		}
		fmt.Printf("  %-6s %-6s %-11s %s%s\n",
			s.Transport, s.Scope, s.State, s.Address, detail)
	}
}

// queryTransports asks the running daemon which routes it holds. On failure it
// falls back to the addresses this process resolved, marked unreachable, so the
// output still names the socket to investigate.
func queryTransportsAt(sock string) ([]transportState, int, bool) {
	client := ipc.Client{SocketPath: sock}
	resp, err := client.Do(ipc.Request{Action: "transports"})
	if err != nil || !resp.Success {
		return []transportState{{
			Transport: "unix", Scope: "system",
			Address: sock, State: "unreachable",
			Detail: errReason(err),
		}}, 0, false
	}
	raw, _ := resp.Data.([]interface{})
	states := make([]transportState, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		s := transportState{}
		s.Transport, _ = m["transport"].(string)
		s.Scope, _ = m["scope"].(string)
		s.Address, _ = m["address"].(string)
		s.State, _ = m["state"].(string)
		s.Detail, _ = m["detail"].(string)
		s.Since, _ = m["since"].(string)
		states = append(states, s)
	}
	sort.Slice(states, func(i, j int) bool {
		if states[i].Transport != states[j].Transport {
			return states[i].Transport < states[j].Transport
		}
		return states[i].Scope < states[j].Scope
	})
	// A login shell can use a different runtime directory from its
	// supervisor. Prefer the answering process over a local PID file.
	pid := resp.DaemonPID
	if pid <= 0 {
		pid = readPidFileInt() // compatibility with older daemons
	}
	return states, pid, true
}

// ipcSocketPath is the socket a status query dials: the one this daemon would
// serve, resolved by the same userpaths rules, so a caller never has to know
// whether it is talking to a root daemon or a user one.
func ipcSocketPath() string { return userpaths.SystemSocketPath() }

func errReason(err error) string {
	if err == nil {
		return "daemon did not answer"
	}
	return err.Error()
}

// readPidFileInt reports the daemon pid for --status, or 0 when unknown.
func readPidFileInt() int {
	path := filepath.Join(userpaths.UserRuntimeDir(), "initd.pid")
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0
	}
	return pid
}

// printPaths reports the addresses this daemon uses, for a tool that needs to
// dial one directly instead of going through systemctl. userpaths already
// centralises the resolution (including the /tmp fallbacks), so exposing it is
// cheaper than every consumer reimplementing the rules and getting them subtly
// different.
func printPaths(asJSON bool) {
	paths := map[string]string{
		"user_socket":        userpaths.UserSocketPath(),
		"system_socket":      userpaths.SystemSocketPath(),
		"system_read_socket": userpaths.SystemReadSocketPath(),
		"user_runtime":       userpaths.UserRuntimeDir(),
		"user_state":         userpaths.UserStateDir(),
		"user_journal":       userpaths.UserJournalDir(),
		"system_journal":     userpaths.SystemJournalDir(),
		"user_bus":           userBusAddress(),
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(paths)
		return
	}
	keys := make([]string, 0, len(paths))
	for k := range paths {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("%-18s %s\n", k, paths[k])
	}
}

// daemonConfig carries the process-level options: where to listen, which
// mode to run, and (for --daemonize) where to record the detached PID.
type daemonConfig struct {
	// showStatus / showPaths answer and exit: they are discovery for tooling,
	// not a mode of running the daemon.
	showStatus bool
	showPaths  bool
	asJSON     bool
	// waitReady makes --daemonize block until the daemon is actually serving.
	// Off by default: a login hook runs on the critical path of every shell and
	// must not wait on daemon startup. Installers and boot scripts opt in.
	waitReady  bool
	socketPath string
	initMode   bool
	daemonize  bool
	pidFile    string
	logFile    string
}

// runtimeDir returns a writable per-uid directory for pid/log files,
// mirroring the XDG_RUNTIME_DIR convention install.sh establishes.
func runtimeDir() string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return d
	}
	uid := os.Getuid()
	if uid == 0 {
		return "/run"
	}
	return fmt.Sprintf("/run/user/%d", uid)
}

func defaultPidFile() string { return filepath.Join(runtimeDir(), "initd.pid") }
func defaultLogFile() string { return filepath.Join(runtimeDir(), "initd-daemon.log") }

// exitHandedOff is the status a --daemonize child exits with when another
// daemon already owns the socket it was asked to serve: the launcher's goal
// (a supervisor running for this uid) is already met.
const exitHandedOff = 3

// spawnDetached re-executes this binary without --daemonize in a new session
// (setsid) with stdio wired to the log file, then waits for the child to
// record its pid file. The parent exits 0 once the child is up; startup
// failures surface through a missing pid file instead of a lost terminal.
func spawnDetached(cfg daemonConfig) error {
	return spawnDetachedAs(cfg, "")
}

// Removing --daemonize also removes the parser's default PID file.
// Carry the resolved path across exec, including for --wait-ready.
func detachedArgs(args []string, pidFile string) []string {
	child := make([]string, 0, len(args)+1)
	hasPIDFile := false
	for _, arg := range args {
		if arg == "--daemonize" {
			continue
		}
		if arg == "--pid-file" || strings.HasPrefix(arg, "--pid-file=") {
			hasPIDFile = true
		}
		child = append(child, arg)
	}
	if !hasPIDFile && pidFile != "" {
		child = append(child, "--pid-file="+pidFile)
	}
	return child
}

// spawnDetachedAs is spawnDetached with the child binary injectable. Empty bin
// means "re-exec ourselves", which is the production path; a test passes a
// helper instead so the launcher's own behaviour can be driven.
func spawnDetachedAs(cfg daemonConfig, bin string) error {
	logPath := cfg.logFile
	if logPath == "" {
		logPath = defaultLogFile()
	}
	if dir := filepath.Dir(logPath); dir != "" {
		_ = os.MkdirAll(dir, dirModeFor(dir))
	}
	maybeRotateLog(logPath)
	logF, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open log file %s: %w", logPath, err)
	}
	defer logF.Close()

	null, err := os.OpenFile("/dev/null", os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("open /dev/null: %w", err)
	}
	defer null.Close()

	childArgs := detachedArgs(os.Args[1:], cfg.pidFile)
	// The child starts with Dir=/, so a bare argv[0] must be resolved before
	// the exec. /proc/self/exe is authoritative; resolving "initd" against the
	// login cwd instead can name an unrelated file (the source tree at
	// ~/initd) and fail --daemonize with EACCES.
	if bin == "" {
		// /proc/self/exe is authoritative; resolving "initd" against the login
		// cwd instead can name an unrelated file (the source tree at ~/initd)
		// and fail --daemonize with EACCES.
		if resolved, execErr := os.Executable(); execErr == nil {
			bin = resolved
		} else {
			bin = os.Args[0]
			if found, lookErr := exec.LookPath(bin); lookErr == nil {
				bin = found
			} else if abs, absErr := filepath.Abs(bin); absErr == nil {
				bin = abs
			}
		}
	}
	cmd := exec.Command(bin, childArgs...)
	cmd.Env = append(os.Environ(), "INITD_DAEMONIZED=1")
	cmd.Dir = "/"
	cmd.Stdin = null
	cmd.Stdout = logF
	cmd.Stderr = logF
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start detached child: %w", err)
	}
	// Detached: do not wait (that would reattach fate to the child).
	//
	// Without --wait-ready the launcher hands the login straight back. A login
	// hook must never sit behind daemon startup: this sits on the critical path
	// of every shell the user opens, and the worst case used to be a flat ten
	// seconds of frozen terminal before an error nobody could act on. The child
	// writes the pid file itself when it is up, so callers that genuinely need
	// readiness poll for that instead - see daemonReady.
	pidPath := cfg.pidFile
	if pidPath == "" {
		pidPath = defaultPidFile()
	}
	if !cfg.waitReady {
		// One liveness check so a child that dies instantly (bad binary,
		// unwritable pid file) is still reported, then get out of the way.
		if status, exited := pollChildExit(cmd.Process.Pid); exited {
			if status == exitHandedOff {
				return nil
			}
			return fmt.Errorf("child exited with status %d before writing %s", status, pidPath)
		}
		return nil
	}
	deadline := time.Now().Add(daemonReadyTimeout)
	for {
		if daemonReady(pidPath, cfg.socketPath, cmd.Process.Pid) {
			return nil
		}
		if status, exited := pollChildExit(cmd.Process.Pid); exited {
			if status == exitHandedOff {
				// The socket belongs to a daemon that is already running, so
				// the state --daemonize was asked to produce holds.
				return nil
			}
			return fmt.Errorf("child exited with status %d before writing %s", status, pidPath)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("daemon did not become ready within %s (pid file %s, socket %s)",
				daemonReadyTimeout, pidPath, cfg.socketPath)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// daemonReadyTimeout bounds --wait-ready. Only the installer and boot scripts
// take that path, never a login, so it can afford to be generous.
const daemonReadyTimeout = 60 * time.Second

// daemonReady reports whether the daemon is actually serving.
//
// The pid file alone was the wrong signal: it is written before the manager has
// loaded its units, so a caller returning on it could immediately issue a
// command the daemon was not yet answering. The control socket accepting a
// connection is what a client actually needs, so that is what gets polled - with
// the pid file still required, because it is what identifies our own child
// rather than a predecessor's.
func daemonReady(pidPath, socketPath string, childPID int) bool {
	if !childWrotePidFile(pidPath, childPID) {
		return false
	}
	if socketPath == "" || strings.HasPrefix(socketPath, "@") {
		// An abstract socket has no path to dial; the pid file is all there is.
		return true
	}
	conn, err := net.DialTimeout("unix", socketPath, 500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// pollChildExit reaps the detached child when it has already exited and
// reports its status. kill(pid,0) still succeeds on the zombie, so checking
// for liveness alone kept the launcher polling for the whole deadline after an
// instance that handed the socket over.
func pollChildExit(pid int) (int, bool) {
	var ws syscall.WaitStatus
	done, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
	if err != nil || done != pid {
		return 0, false
	}
	return ws.ExitStatus(), true
}

// dirModeFor keeps per-user runtime dirs private: /run/user/* and the
// XDG runtime dir are 0700 on a normal system, so creating them 0755 would
// leak pid files and sockets to other users.
func dirModeFor(path string) os.FileMode {
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" && (path == xdg || len(path) > len(xdg)+1 && path[:len(xdg)+1] == xdg+"/") {
		return 0o700
	}
	if len(path) > len("/run/user/") && path[:len("/run/user/")] == "/run/user/" {
		return 0o700
	}
	return 0o755
}

// writePidFile records the daemon PID so hooks and boot scripts can wait on
// a file instead of pgrep. Stale files from a dead owner are replaced.
func writePidFile(path string) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, dirModeFor(dir)); err != nil {
			return err
		}
	}
	if raw, err := os.ReadFile(path); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 1 {
			if proc, err := os.FindProcess(pid); err == nil {
				if err := proc.Signal(syscall.Signal(0)); err == nil {
					return fmt.Errorf("pid file %s already owned by live PID %d", path, pid)
				}
				if errors.Is(err, syscall.EPERM) {
					// The process exists but belongs to another user;
					// overwriting its pid file would hijack it.
					return fmt.Errorf("pid file %s already owned by live PID %d", path, pid)
				}
			}
		}
	}
	return os.WriteFile(path, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o644)
}

// maxDetachedLog is the point at which the detach log rotates: the daemon
// appends there forever, so without a cap one verbose unit fills the disk.
const maxDetachedLog = 64 << 20

// maybeRotateLog moves a full detach log aside (keeping one backup) so it
// stays bounded across months of appends.
func maybeRotateLog(path string) {
	st, err := os.Stat(path)
	if err != nil || st.Size() <= maxDetachedLog {
		return
	}
	_ = os.Remove(path + ".prev")
	_ = os.Rename(path, path+".prev")
}

// childWrotePidFile reports whether pidPath already names our child. The
// detach parent waits on the pid file, and a stale file from a previous
// crash (naming some other pid) must not count as a successful start.
func childWrotePidFile(pidPath string, childPid int) bool {
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	return err == nil && pid == childPid
}

func parseArgs(args []string) (daemonConfig, error) {
	cfg := daemonConfig{socketPath: "/run/initd.sock", initMode: true}
	socketProvided := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-h" || arg == "--help" || arg == "-help":
			printHelp()
			os.Exit(0)
		case arg == "-V" || arg == "--version":
			printVersion()
			os.Exit(0)
		case arg == "--status":
			cfg.showStatus = true
		case arg == "--print-paths":
			cfg.showPaths = true
		case arg == "--json":
			cfg.asJSON = true
		case arg == "--init":
			cfg.initMode = true
		case arg == "--daemonize":
			cfg.daemonize = true
		case arg == "--wait-ready":
			cfg.waitReady = true
		case arg == "--pid-file":
			i++
			if i >= len(args) {
				return cfg, fmt.Errorf("--pid-file requires a path")
			}
			cfg.pidFile = args[i]
		case strings.HasPrefix(arg, "--pid-file="):
			cfg.pidFile = strings.TrimPrefix(arg, "--pid-file=")
		case arg == "--log-file":
			i++
			if i >= len(args) {
				return cfg, fmt.Errorf("--log-file requires a path")
			}
			cfg.logFile = args[i]
		case strings.HasPrefix(arg, "--log-file="):
			cfg.logFile = strings.TrimPrefix(arg, "--log-file=")
		case arg == "--socket":
			socketProvided = true
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				cfg.socketPath = args[i+1]
				i++
			}
		case strings.HasPrefix(arg, "--socket="):
			socketProvided = true
			value := strings.TrimPrefix(arg, "--socket=")
			if value != "" {
				cfg.socketPath = value
			}
		case arg == "":
			continue
		default:
			return cfg, fmt.Errorf("unknown argument: %s", arg)
		}
	}

	if socketProvided {
		cfg.initMode = false
	}
	if cfg.daemonize && cfg.pidFile == "" {
		cfg.pidFile = defaultPidFile()
	}

	return cfg, nil
}

// protectFromOOM lowers /proc/self/oom_score_adj best-effort so the
// supervisor survives memory pressure longer than the units it watches.
// -500 mirrors a protected system daemon: adjustable by admins afterwards,
// still killable when truly nothing else can go. Failures (read-only
// /proc, containers, non-Linux) are silent by design.
func protectFromOOM() {
	f, err := os.OpenFile("/proc/self/oom_score_adj", os.O_WRONLY, 0)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.WriteString("-500"); err != nil {
		logging.KernelPrintf(os.Stderr, "initd", os.Getpid(),
			"oom_score_adj not writable: %v", err)
	}
}

func printHelp() {
	fmt.Printf(`Usage: initd [OPTIONS...]

Default behavior:
  Running initd with NO arguments defaults to init/supervisor mode (equivalent to --init).

Options:
  --init               Run as init/supervisor (autostart enabled units).
  --socket[=PATH]      Run as a pure daemon/service manager without init/PID1 behaviors.
                       If PATH omitted, defaults to /run/initd.sock.
  --wait-ready         With --daemonize, block until the control socket is
                       accepting connections (not merely until the pid file
                       appears). For installers and boot scripts; a login hook
                       must not wait, so this is off by default.
  --daemonize          Detach into a new session (setsid), wire stdio to the
                       log file and record a pid file, then exit 0. Combine
                       with --init for boot/login hooks.
  --pid-file[=PATH]    Write the daemon PID here (default $XDG_RUNTIME_DIR/initd.pid).
                       Implied by --daemonize.
  --log-file[=PATH]    Append daemon output here when detaching
                       (default $XDG_RUNTIME_DIR/initd-daemon.log).
  --status             Report every route to this daemon (unix sockets, D-Bus names) and
                       whether each is live, then exit. --json for machine-readable.
  --print-paths        Report the socket, runtime, state and journal paths in use, then
                       exit. --json for machine-readable.
  --json               With --status or --print-paths, emit JSON.
  -h, --help           Show this help.
  -V, --version        Show version.

Report bugs to: https://github.com/prabhatkrmishra/initd.git
`)
}

func printVersion() {
	fmt.Printf(
		"initd (initd) %s by prabhatkrmishra (https://github.com/prabhatkrmishra/initd.git) MIT License\n",
		initdVersion,
	)
}
