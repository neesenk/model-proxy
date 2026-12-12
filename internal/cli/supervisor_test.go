package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	configdomain "model-proxy/internal/config"
)

type fakeSupervisorWorker struct {
	pid      int
	waitCh   chan error
	signals  chan os.Signal
	killed   chan struct{}
	graceful bool
	waitOnce sync.Once
	killOnce sync.Once
}

func newFakeSupervisorWorker(pid int, graceful bool) *fakeSupervisorWorker {
	return &fakeSupervisorWorker{
		pid:      pid,
		waitCh:   make(chan error, 1),
		signals:  make(chan os.Signal, 8),
		killed:   make(chan struct{}),
		graceful: graceful,
	}
}

func (w *fakeSupervisorWorker) PID() int    { return w.pid }
func (w *fakeSupervisorWorker) Wait() error { return <-w.waitCh }

func (w *fakeSupervisorWorker) Signal(sig os.Signal) error {
	w.signals <- sig
	if w.graceful && sig == syscall.SIGTERM {
		w.waitOnce.Do(func() { w.waitCh <- nil })
	}
	return nil
}

func (w *fakeSupervisorWorker) Kill() error {
	w.killOnce.Do(func() {
		close(w.killed)
		w.waitOnce.Do(func() { w.waitCh <- errors.New("killed") })
	})
	return nil
}

func supervisorTestEnv(t *testing.T) (DaemonEnv, Args, string) {
	t.Helper()
	logFile := filepath.Join(t.TempDir(), "daemon", "model-proxy.log")
	if err := os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
		t.Fatalf("create log directory: %v", err)
	}
	sa := Args{Config: "test-config.yaml"}
	env := DaemonEnv{LoadConfig: func(path string) (*configdomain.Config, error) {
		if path != sa.Config {
			t.Fatalf("LoadConfig path = %q, want %q", path, sa.Config)
		}
		return &configdomain.Config{LogFile: logFile}, nil
	}}
	return env, sa, PidFilePath(logFile)
}

func readyTimer() <-chan time.Time {
	ch := make(chan time.Time, 1)
	ch <- time.Time{}
	return ch
}

func neverTimer() <-chan time.Time { return make(chan time.Time) }

func waitTestSignal(t *testing.T, ch <-chan os.Signal) os.Signal {
	t.Helper()
	select {
	case sig := <-ch:
		return sig
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for worker signal")
		return nil
	}
}

func waitSupervisorResult(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSupervisor: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("runSupervisor did not return")
	}
}

// supervisorArgs must forward --log-file: without it the supervisor resolves a
// different log (and pid) file than the parent claimed in Daemonize whenever
// the flag is set.
func TestSupervisorArgsForwardsLogFile(t *testing.T) {
	if got, want := supervisorArgs(Args{Config: "c.yaml"}), []string{"serve", "--config", "c.yaml"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("supervisorArgs(no log file) = %v, want %v", got, want)
	}
	got := supervisorArgs(Args{Config: "c.yaml", LogFile: "/tmp/x.log"})
	want := []string{"serve", "--config", "c.yaml", "--log-file", "/tmp/x.log"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("supervisorArgs(log file) = %v, want %v", got, want)
	}
}

// waitForProcessExit reports a dead process immediately and a live one only
// after the deadline (bounded poll, never a fixed sleep).
func TestWaitForProcessExit(t *testing.T) {
	// Dead: spawn and reap a child so its pid is definitively gone.
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	if !waitForProcessExit(dead.Process, time.Second) {
		t.Fatal("waitForProcessExit(dead) = false, want true")
	}

	// Alive (self): must hit the deadline and report still-running.
	self, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if waitForProcessExit(self, 80*time.Millisecond) {
		t.Fatal("waitForProcessExit(self) = true, want false")
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("waitForProcessExit(self) waited %s, far beyond its deadline", waited)
	}
}

// stopDaemonHelper is a child that ignores SIGTERM (signal.Notify) and can only
// be stopped by SIGKILL — the stand-in for a stuck daemon.
func TestStopDaemonHelper(t *testing.T) {
	if os.Getenv("MP_STOP_HELPER") != "1" {
		t.Skip("helper subprocess only")
	}
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	<-make(chan struct{}) // block until SIGKILL
}

// Regression: `serve stop` printed "✓ Killed." immediately after SIGKILL,
// while the daemon could still be running (holding the listen port). After
// stopDaemonProcess returns claiming the kill, the process must really be gone.
func TestStopDaemonProcess_WaitsForExitAfterKill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM/SIGKILL liveness semantics differ on Windows")
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestStopDaemonHelper", "--", "stop-helper")
	cmd.Env = append(os.Environ(), "MP_STOP_HELPER=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Reap the child as soon as SIGKILL lands, so Signal(0) on its pid fails
	// instead of reporting a zombie. The cleanup is the single waitDone
	// consumer — reading it in the body too would deadlock the cleanup.
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-waitDone })

	proc, err := os.FindProcess(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	pidPath := filepath.Join(t.TempDir(), "daemon.pid")
	if err := WritePidFile(pidPath, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}

	// Short graceful budget: the helper ignores SIGTERM, so this escalates to
	// SIGKILL quickly and then verifies the exit (the production budget is 5s).
	stopDaemonProcess(proc, cmd.Process.Pid, pidPath, 150*time.Millisecond, stopKillExitWait, func(s string) string { return s }, func(s string) string { return s })

	if err := proc.Signal(syscall.Signal(0)); err == nil {
		t.Fatal("process still signalable after stopDaemonProcess reported the kill")
	}
	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Fatalf("pid file not removed on kill path: %v", err)
	}
}

// TestRunSupervisorSIGINTAlsoShutsDown: the signal dispatch must treat SIGINT
// as a graceful shutdown exactly like SIGTERM (Ctrl-C on a foreground serve).
// A dispatch table that only lists SIGTERM would leave the supervisor deaf to
// Ctrl-C without any test noticing.
func TestRunSupervisorSIGINTAlsoShutsDown(t *testing.T) {
	env, sa, _ := supervisorTestEnv(t)
	sigCh := make(chan os.Signal, 1)
	worker := newFakeSupervisorWorker(7061, true)

	spawned := make(chan struct{}, 1)
	deps := supervisorDeps{
		spawn: func(DaemonEnv, Args) supervisorWorker {
			spawned <- struct{}{}
			return worker
		},
		signals: sigCh,
		after: func(d time.Duration) <-chan time.Time {
			return neverTimer()
		},
		now: time.Now,
		pid: func() int { return 7060 },
	}
	done := make(chan error, 1)
	go func() { done <- runSupervisor(env, sa, deps) }()
	// Send only after the worker exists: a signal that lands before spawn is
	// (by design) consumed by the pre-spawn exit check and never forwarded.
	<-spawned
	sigCh <- syscall.SIGINT
	if got := waitTestSignal(t, worker.signals); got != syscall.SIGTERM {
		t.Fatalf("worker signal after supervisor SIGINT = %v, want forwarded SIGTERM", got)
	}
	waitSupervisorResult(t, done)
}

func TestRunSupervisorSpawnFailureBackoff(t *testing.T) {
	env, sa, _ := supervisorTestEnv(t)
	sigCh := make(chan os.Signal, 1)
	worker := newFakeSupervisorWorker(7001, true)
	var spawnCalls int
	var backoffs []time.Duration

	deps := supervisorDeps{
		spawn: func(DaemonEnv, Args) supervisorWorker {
			spawnCalls++
			if spawnCalls <= 2 {
				return nil
			}
			sigCh <- syscall.SIGTERM
			return worker
		},
		signals: sigCh,
		after: func(d time.Duration) <-chan time.Time {
			if d == SupervisorWorkerStopWait {
				return neverTimer()
			}
			backoffs = append(backoffs, d)
			return readyTimer()
		},
		now: time.Now,
		pid: func() int { return 7000 },
	}

	if err := runSupervisor(env, sa, deps); err != nil {
		t.Fatalf("runSupervisor: %v", err)
	}
	if spawnCalls != 3 {
		t.Fatalf("spawn calls = %d, want 3", spawnCalls)
	}
	if len(backoffs) != 2 || backoffs[0] != time.Second || backoffs[1] != 2*time.Second {
		t.Fatalf("spawn-failure backoffs = %v, want [1s 2s]", backoffs)
	}
	if got := waitTestSignal(t, worker.signals); got != syscall.SIGTERM {
		t.Fatalf("worker signal = %v, want SIGTERM", got)
	}
}

func TestRunSupervisorRestartsCrashedWorkerAfterBackoff(t *testing.T) {
	env, sa, _ := supervisorTestEnv(t)
	sigCh := make(chan os.Signal, 1)
	crashed := newFakeSupervisorWorker(7051, false)
	crashed.waitCh <- errors.New("worker crashed")
	restarted := newFakeSupervisorWorker(7052, true)
	firstSpawned := make(chan struct{}, 1)
	secondSpawned := make(chan struct{}, 1)
	backoffRequested := make(chan time.Duration, 1)
	backoffElapsed := make(chan time.Time, 1)
	var spawnCalls atomic.Int32

	deps := supervisorDeps{
		spawn: func(DaemonEnv, Args) supervisorWorker {
			switch spawnCalls.Add(1) {
			case 1:
				firstSpawned <- struct{}{}
				return crashed
			case 2:
				secondSpawned <- struct{}{}
				return restarted
			default:
				t.Fatal("unexpected third worker spawn")
				return nil
			}
		},
		signals: sigCh,
		after: func(d time.Duration) <-chan time.Time {
			if d == time.Second {
				backoffRequested <- d
				return backoffElapsed
			}
			return neverTimer()
		},
		now: func() time.Time { return time.Unix(100, 0) },
		pid: func() int { return 7050 },
	}
	done := make(chan error, 1)
	go func() { done <- runSupervisor(env, sa, deps) }()
	<-firstSpawned

	select {
	case got := <-backoffRequested:
		if got != time.Second {
			t.Fatalf("restart backoff = %s, want 1s", got)
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor did not enter restart backoff")
	}
	if got := spawnCalls.Load(); got != 1 {
		t.Fatalf("spawn calls before backoff elapsed = %d, want 1", got)
	}
	backoffElapsed <- time.Time{}
	select {
	case <-secondSpawned:
	case <-time.After(time.Second):
		t.Fatal("supervisor did not spawn replacement worker")
	}

	sigCh <- syscall.SIGTERM
	if got := waitTestSignal(t, restarted.signals); got != syscall.SIGTERM {
		t.Fatalf("replacement worker signal = %v, want SIGTERM", got)
	}
	waitSupervisorResult(t, done)
	if got := spawnCalls.Load(); got != 2 {
		t.Fatalf("spawn calls = %d, want 2", got)
	}
	select {
	case sig := <-crashed.signals:
		t.Fatalf("crashed worker received unexpected signal %v", sig)
	default:
	}
}

func TestRunSupervisorForwardsSIGHUPWithoutRespawn(t *testing.T) {
	env, sa, _ := supervisorTestEnv(t)
	sigCh := make(chan os.Signal, 4)
	worker := newFakeSupervisorWorker(7101, true)
	spawned := make(chan struct{}, 1)
	secondSpawn := make(chan struct{}, 1)
	var spawnCalls atomic.Int32

	deps := supervisorDeps{
		spawn: func(DaemonEnv, Args) supervisorWorker {
			if spawnCalls.Add(1) == 1 {
				spawned <- struct{}{}
				return worker
			}
			secondSpawn <- struct{}{}
			return newFakeSupervisorWorker(7102, true)
		},
		signals: sigCh,
		after:   func(time.Duration) <-chan time.Time { return neverTimer() },
		now:     time.Now,
		pid:     func() int { return 7100 },
	}
	done := make(chan error, 1)
	go func() { done <- runSupervisor(env, sa, deps) }()
	<-spawned

	for i := 0; i < 2; i++ {
		sigCh <- syscall.SIGHUP
		select {
		case sig := <-worker.signals:
			if sig != syscall.SIGHUP {
				t.Fatalf("forwarded signal %d = %v, want SIGHUP", i, sig)
			}
		case <-secondSpawn:
			t.Fatal("SIGHUP spawned a second worker while the first was still running")
		case err := <-done:
			t.Fatalf("supervisor returned after SIGHUP: %v", err)
		case <-time.After(time.Second):
			t.Fatal("SIGHUP was not forwarded")
		}
	}

	sigCh <- syscall.SIGTERM
	if got := waitTestSignal(t, worker.signals); got != syscall.SIGTERM {
		t.Fatalf("shutdown signal = %v, want SIGTERM", got)
	}
	waitSupervisorResult(t, done)
	if got := spawnCalls.Load(); got != 1 {
		t.Fatalf("spawn calls = %d, want 1", got)
	}
}

func TestRunSupervisorSIGTERMWaitsAndCleansPID(t *testing.T) {
	env, sa, pidPath := supervisorTestEnv(t)
	sigCh := make(chan os.Signal, 1)
	worker := newFakeSupervisorWorker(7201, true)
	spawned := make(chan struct{}, 1)
	deps := supervisorDeps{
		spawn: func(DaemonEnv, Args) supervisorWorker {
			spawned <- struct{}{}
			return worker
		},
		signals: sigCh,
		after:   func(time.Duration) <-chan time.Time { return neverTimer() },
		now:     time.Now,
		pid:     func() int { return 7200 },
	}
	done := make(chan error, 1)
	go func() { done <- runSupervisor(env, sa, deps) }()
	<-spawned

	pidBytes, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("read live pid file: %v", err)
	}
	if got, want := string(pidBytes), "7200\n"; got != want {
		t.Fatalf("pid file = %q, want %q", got, want)
	}

	sigCh <- syscall.SIGTERM
	if got := waitTestSignal(t, worker.signals); got != syscall.SIGTERM {
		t.Fatalf("worker signal = %v, want SIGTERM", got)
	}
	waitSupervisorResult(t, done)
	select {
	case <-worker.killed:
		t.Fatal("graceful worker was killed")
	default:
	}
	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Fatalf("pid file remains after supervisor exit: %v", err)
	}
}

func TestRunSupervisorSIGTERMKillsAfterTimeout(t *testing.T) {
	env, sa, _ := supervisorTestEnv(t)
	sigCh := make(chan os.Signal, 1)
	worker := newFakeSupervisorWorker(7301, false)
	spawned := make(chan struct{}, 1)
	deps := supervisorDeps{
		spawn: func(DaemonEnv, Args) supervisorWorker {
			spawned <- struct{}{}
			return worker
		},
		signals: sigCh,
		after: func(d time.Duration) <-chan time.Time {
			if d != SupervisorWorkerStopWait {
				t.Fatalf("timer duration = %s, want %s", d, SupervisorWorkerStopWait)
			}
			return readyTimer()
		},
		now: time.Now,
		pid: func() int { return 7300 },
	}
	done := make(chan error, 1)
	go func() { done <- runSupervisor(env, sa, deps) }()
	<-spawned

	sigCh <- syscall.SIGTERM
	if got := waitTestSignal(t, worker.signals); got != syscall.SIGTERM {
		t.Fatalf("worker signal = %v, want SIGTERM", got)
	}
	waitSupervisorResult(t, done)
	select {
	case <-worker.killed:
	default:
		t.Fatal("stuck worker was not killed after timeout")
	}
}

func TestDaemonize_CreatesMissingPidParentDir(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "nested", "dir", "serve.log")
	env := DaemonEnv{
		LoadConfig: func(string) (*configdomain.Config, error) {
			return &configdomain.Config{LogFile: logFile}, nil
		},
		Executable: filepath.Join(dir, "no-such-binary"),
	}
	err := Daemonize(env, Args{Config: "c.yaml", LogFile: logFile})
	if err == nil || !strings.Contains(err.Error(), "start supervisor:") {
		t.Fatalf("Daemonize err = %v, want 'start supervisor:' after creating pid dir and claiming pid", err)
	}
	if info, serr := os.Stat(filepath.Dir(PidFilePath(logFile))); serr != nil || !info.IsDir() {
		t.Fatalf("pid parent dir not created: err=%v", serr)
	}
}

func TestSpawnWorker_ForwardsLogFile(t *testing.T) {
	bin, err := exec.LookPath("true")
	if err != nil {
		t.Skip("true binary not found")
	}
	cmd := SpawnWorker(DaemonEnv{Executable: bin}, Args{Config: "c.yaml", LogFile: "/tmp/worker.log"})
	if cmd == nil {
		t.Fatal("SpawnWorker returned nil")
	}
	defer func() { _ = cmd.Wait() }()
	want := []string{bin, "serve", "--config", "c.yaml", "--log-file", "/tmp/worker.log"}
	if !reflect.DeepEqual(cmd.Args, want) {
		t.Fatalf("SpawnWorker cmd.Args = %v, want %v", cmd.Args, want)
	}
}

func TestResolveDaemonPid_EPERMPreservesPidFile(t *testing.T) {
	id := func(s string) string { return s }
	for _, permErr := range []error{syscall.EPERM, os.ErrPermission} {
		t.Run(permErr.Error(), func(t *testing.T) {
			env, sa, pidPath := supervisorTestEnv(t)
			if err := WritePidFile(pidPath, 4242); err != nil {
				t.Fatal(err)
			}
			signalFn := func(_ *os.Process, _ syscall.Signal) error { return permErr }

			_, gotPid, gotPath, ok := resolveDaemonPidWithSignal(env, sa, id, id, signalFn)
			if !ok || gotPid != 4242 || gotPath != pidPath {
				t.Fatalf("resolveDaemonPidWithSignal = (pid=%d, path=%q, ok=%v), want (4242, %q, true)", gotPid, gotPath, ok, pidPath)
			}
			if _, err := os.Stat(pidPath); err != nil {
				t.Fatalf("pid file was removed on EPERM: %v", err)
			}
			if err := cmdStopWithSignal(env, sa, id, id, id, signalFn); err == nil {
				t.Fatal("cmdStopWithSignal succeeded on EPERM, want error")
			}
			if _, err := os.Stat(pidPath); err != nil {
				t.Fatalf("cmdStopWithSignal removed pid file on EPERM: %v", err)
			}
			if err := cmdReloadWithSignal(env, sa, id, id, id, signalFn); err == nil {
				t.Fatal("cmdReloadWithSignal succeeded on EPERM, want error")
			}
			if _, err := os.Stat(pidPath); err != nil {
				t.Fatalf("cmdReloadWithSignal removed pid file on EPERM: %v", err)
			}
		})
	}
}
