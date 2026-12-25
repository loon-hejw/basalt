package microvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/netutil"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/driver"
	"github.com/hejw/basalt/internal/rpc"
)

const (
	SupervisorCommand = "_supervise"
	SupervisorReadyFD = 3
	toolDrainTimeout  = rpc.MaxTimeout * time.Second
	guestStopTimeout  = 30 * time.Second
	stopTimeout       = toolDrainTimeout + guestStopTimeout + 30*time.Second
)

// SupervisorLauncher starts the supplied management executable and waits for its JSON readiness reply.
func SupervisorLauncher(exe string, configs ...string) func(string, string, int, ...string) error {
	return func(profile, id string, uid int, mode ...string) error {
		r, w, err := os.Pipe()
		if err != nil {
			return err
		}
		defer r.Close()
		cmd := exec.Command(exe, append([]string{SupervisorCommand, profile, id, strconv.Itoa(uid)}, mode...)...)
		if len(configs) == 1 {
			cmd.Env = append(os.Environ(), "BASALT_VM_CONFIG="+configs[0])
		}
		cmd.ExtraFiles, cmd.SysProcAttr = []*os.File{w}, &syscall.SysProcAttr{Setsid: true}
		if err = cmd.Start(); err != nil {
			w.Close()
			return err
		}
		w.Close()
		go cmd.Wait()
		var reply string
		if err = json.NewDecoder(r).Decode(&reply); err != nil {
			return fmt.Errorf("supervisor startup: %w", err)
		}
		if reply != "" {
			return errors.New(reply)
		}
		return nil
	}
}

func (c Config) Start(id string) error {
	if c.launch == nil {
		return errors.New("supervisor launcher is required")
	}
	s, t, err := c.Find(id)
	if err != nil {
		return err
	}
	s.Close()
	if t.Binding {
		return errors.New("warm member is being consumed")
	}
	uid := 0
	if !t.ClusterManaged {
		if uid, err = OperatorUID(); err != nil {
			return err
		}
	}
	return c.launch(t.Storage, id, uid)
}

type supervisor struct {
	resume     string
	retireWarm bool
	config     Config
	store      *Store
	task       Task
	machine    *machine
	uid        int
	local      string
	ready      *os.File
	reply      chan error
	admin      *http.Server
}

func (c Config) Supervise(profile, id string, uid int, ready *os.File, mode ...string) error {
	s := supervisor{config: c, uid: uid, ready: ready, local: filepath.Join(netutil.RunDir, id)}
	if len(mode) != 0 {
		if len(mode) != 1 || mode[0] != "memory" && mode[0] != "allow-disk" {
			return errors.New("invalid resume mode")
		}
		s.resume = mode[0]
	}
	err := s.claimAndRun(profile, id)
	if err != nil && s.ready != nil {
		s.notify(err.Error())
	}
	if s.reply != nil {
		s.reply <- err
	}
	if s.admin != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if shutdownErr := s.admin.Shutdown(ctx); shutdownErr != nil {
			err = errors.Join(err, shutdownErr, s.admin.Close())
		}
	}
	return err
}

func (s *supervisor) notify(message string) {
	_ = json.NewEncoder(s.ready).Encode(message)
	_ = s.ready.Close()
	s.ready = nil
}

func (s *supervisor) claimAndRun(profile, id string) error {
	if !taskid.Valid(id) || s.uid < 0 {
		return errors.New("invalid supervisor arguments")
	}
	if err := KVM(); err != nil {
		return err
	}
	store, err := s.config.Open(profile)
	if err != nil {
		return err
	}
	defer store.Close()
	return s.withWriter(store, id, func() error { return s.run(profile) })
}

func (s *supervisor) withWriter(store *Store, id string, run func() error) error {
	want := taskstate.Stopped
	if s.resume != "" {
		want = taskstate.Paused
	}
	task, lock, err := store.claimWriter(id, true, want)
	if err != nil {
		return err
	}
	s.store, s.task, s.retireWarm = store, task, task.Binding
	err = run()
	if s.retireWarm {
		ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
		defer cancel()
		branch, branchErr := branchLock(ctx, store.task(id), false)
		if branchErr != nil {
			return errors.Join(err, branchErr, lock.Close())
		}
		return errors.Join(err, store.retire(ctx, id, lock, branch))
	}
	return errors.Join(err, lock.Close())
}

func (s *supervisor) run(profile string) error {
	t := s.task
	if t.Spec != nil {
		if t.Spec.Mode == driver.ModeJob {
			if err := safefs.WorkspaceTarget(t.Spec.WorkingDir); err != nil {
				return err
			}
		}
		if err := t.Spec.CheckPolicy(); err != nil {
			return err
		}
	}
	if t.Storage != profile {
		return errors.New("storage profile mismatch")
	}
	if t.ClusterManaged && s.uid != 0 {
		return errors.New("cluster tools require the worker identity")
	}
	if t.Workspace != nil && s.uid != t.Operator {
		return errors.New("workspace session belongs to a different host operator")
	}
	if err := os.MkdirAll(netutil.RunDir, 0711); err != nil {
		return err
	}
	if err := os.Chmod(netutil.RunDir, 0711); err != nil {
		return err
	}
	if err := os.Mkdir(s.local, 0711); err != nil {
		return fmt.Errorf("create local task directory: %w", err)
	}
	err := os.Chmod(s.local, 0711)
	if err == nil {
		err = s.runDisk()
	}
	return errors.Join(err, os.RemoveAll(s.local))
}

func (s *supervisor) runDisk() error {
	dir, previous, paths := s.store.task(s.task.ID), s.task.Checkpoint, s.config.VM
	if err := os.MkdirAll(paths.JailBase, 0700); err != nil {
		return err
	}
	m := newMachine(s.task.ID, paths)
	if _, err := os.Lstat(filepath.Dir(m.jail)); !os.IsNotExist(err) {
		return errors.New("existing or inaccessible task jail")
	}
	s.machine = m
	m.snapshotAPI = s.task.GuestInit && s.task.Spec != nil && s.task.Spec.Mode == driver.ModeSession
	if s.resume != "" {
		if err := s.prepareResume(); err != nil {
			return err
		}
	}
	disk, err := os.OpenFile(filepath.Join(dir, "root.ext4"), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer disk.Close()
	if err = m.prepare(s.config, s.store, s.task); err != nil {
		return errors.Join(err, m.close())
	}
	if s.task.Host, err = os.Hostname(); err != nil {
		return errors.Join(err, m.close())
	}
	s.task.State = taskstate.Starting
	if s.resume != "" {
		s.task.State = taskstate.Resuming
	}
	if err = save(dir, s.task); err != nil {
		return errors.Join(err, m.close())
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	err = s.serve()
	m.kill()
	err = errors.Join(err, m.close())
	if err != nil && s.resume != "" && s.ready != nil {
		return errors.Join(err, s.rollbackResume())
	}
	if err == nil && s.task.State != taskstate.Paused {
		s.task.Checkpoint, s.task.ResumeMode = "", ""
	}
	if err := s.store.finish(s.task, disk, err); err != nil {
		return err
	}
	if taskid.Valid(previous) && s.task.Checkpoint != previous && !hasNamedCheckpoint(dir, previous) {
		return errors.Join(os.RemoveAll(filepath.Join(dir, "memory-"+previous)), os.RemoveAll(s.localCheckpoint(previous)))
	}
	return nil
}

func (s *supervisor) serve() error {
	m := s.machine
	if err := m.launch(s.task.ID); err != nil {
		return err
	}
	if m.restore != nil {
		if err := s.loadMemory(); err != nil {
			return err
		}
	} else if err := m.boot(); err != nil {
		return err
	}
	if spec := s.task.Spec; spec != nil && spec.Policy != nil && m.restore == nil {
		if err := pushGuestPolicy(m.guest, spec.Policy, m.ca); err != nil {
			return err
		}
	}
	startCtx, startCancel := context.WithTimeout(context.Background(), toolDrainTimeout)
	initial := *s
	tools, err := initial.startTools(startCtx)
	startCancel()
	if err != nil {
		return err
	}
	return s.serveTools(tools, toolDrainTimeout)
}

func (s *supervisor) serveTools(tools *toolServer, drainTimeout time.Duration) error {
	m := s.machine
	defer func() { tools.close() }()
	defer m.kill()
	ctrl, err := netutil.PrivateListener(filepath.Join(s.local, "control.sock"), 0)
	if err != nil {
		return err
	}
	defer ctrl.Close()
	type cpRes struct {
		info CheckpointInfo
		err  error
	}
	type cpReq struct {
		id, name string
		reply    chan cpRes
	}
	stops, pauses, checkpoints, bindings, closing := make(chan chan error), make(chan chan error), make(chan cpReq), make(chan bindingRequest), make(chan struct{})
	defer close(closing)
	control := claimAdmin(stopHandler(stops, closing), bindings, closing)
	adminOps := &toolServer{}
	install := adminOps.handler(s.withBranchLease(m.installPackages))
	s.admin = rpc.Serve(ctrl, func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
		switch r.Op {
		case rpc.OpSnapshotSupport:
			if !m.snapshotAPI {
				return rpc.Result{}, rpc.ErrUnknownTool
			}
			return m.guest.Call(ctx, r)
		case opCheckpointMemory:
			reply := make(chan cpRes, 1)
			res, err := sendControl(ctx, closing, checkpoints, cpReq{r.Path, r.Cursor, reply}, reply, ErrAlreadyStopping)
			if err != nil {
				return rpc.Result{}, err
			}
			if res.err != nil {
				return rpc.Result{}, res.err
			}
			raw, err := json.Marshal(res.info)
			return rpc.Result{Data: raw}, err
		case opPauseMemory:
			reply := make(chan error, 1)
			res, err := sendControl(ctx, closing, pauses, reply, reply, ErrAlreadyStopping)
			if err != nil {
				return rpc.Result{}, err
			}
			return rpc.Result{}, res
		case "branch_process_idle":
			select {
			case m.mutations <- struct{}{}:
				defer m.unlockMutation()
			default:
				return rpc.Result{}, rpc.ErrActiveProcesses
			}
			return rpc.Result{}, s.ensureProcessesIdle(ctx)
		case rpc.OpInstall:
			return install(ctx, r)
		default:
			return control(ctx, r)
		}
	}, adminOps.httpHandler(http.HandlerFunc(s.branchWorkspace)))
	s.task.State, s.task.Binding = taskstate.Running, false
	if err = save(s.store.task(s.task.ID), s.task); err != nil {
		s.task.Binding = s.retireWarm
		return err
	}
	s.retireWarm = false
	s.notify("")
	for {
		select {
		case req := <-checkpoints:
			info, err := s.checkpointMemory(tools, adminOps, req.id, req.name)
			req.reply <- cpRes{info, err}
			if s.task.State == taskstate.Faulted {
				return err
			}
		case reply := <-pauses:
			err := s.pauseMemory(tools, adminOps)
			if s.task.State == taskstate.Faulted || err == nil {
				s.reply = reply
				return err
			}
			reply <- err
		case req := <-bindings:
			if !s.task.ClusterManaged || s.task.Spec == nil || !reflect.DeepEqual(*s.task.Spec, req.spec.WarmSource()) {
				req.reply <- errors.New("warm disk assignment changed")
				continue
			}
			fresh, err := s.bindTools(req, tools, stops)
			req.reply <- err
			if err != nil {
				s.retireWarm = true
				var stopErr error
				select {
				case <-m.done:
					stopErr = m.waitErr
				default:
					stopErr = m.stop()
				}
				if s.reply != nil {
					return stopErr
				}
				return errors.Join(err, stopErr)
			}
			tools = fresh
		case s.reply = <-stops:
			ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
			defer cancel()
			adminOps.stopAccepting()
			tools.stopAccepting()
			if err := tools.retireProcesses(ctx, m.guest); err != nil {
				return err
			}
			if err := adminOps.drainContext(ctx); err != nil {
				return fmt.Errorf("drain package operations: %w", err)
			}
			if err := tools.drainContext(ctx); err != nil {
				return fmt.Errorf("drain tools: %w", err)
			}
			return m.stop()
		case <-m.done:
			return fmt.Errorf("VM exited without a clean stop (%v): %s", m.waitErr, m.logs.String())
		}
	}
}

var ErrAlreadyStopping = errors.New("task already stopping")

func stopHandler(stops chan<- chan error, closing <-chan struct{}) rpc.Handler {
	var once sync.Once
	done := make(chan struct{})
	var outcome error
	return func(ctx context.Context, r rpc.Request) (rpc.Result, error) {
		if r.Op != rpc.OpStop {
			return rpc.Result{}, errors.New("expected stop")
		}
		once.Do(func() {
			go func() {
				defer close(done)
				reply := make(chan error, 1)
				select {
				case stops <- reply:
					outcome = <-reply
				case <-closing:
					outcome = ErrAlreadyStopping
				}
			}()
		})
		select {
		case <-done:
			return rpc.Result{}, outcome
		case <-ctx.Done():
			return rpc.Result{}, ctx.Err()
		}
	}
}

func Stop(id string) error { return StopContext(context.Background(), id) }

func StopContext(ctx context.Context, id string) error {
	if !taskid.Valid(id) {
		return errors.New("invalid task ID")
	}
	ctx, cancel := context.WithTimeout(ctx, stopTimeout)
	defer cancel()
	_, err := controlClient(id).Call(ctx, rpc.Request{Op: rpc.OpStop})
	if err != nil && err.Error() == ErrAlreadyStopping.Error() {
		return ErrAlreadyStopping
	}
	return err
}
