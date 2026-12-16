package cluster

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/hejw/basalt/internal/tracecontext"
	"log"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/hejw/basalt/internal/core/keylock"
	"github.com/hejw/basalt/internal/core/taskstate"
	"github.com/hejw/basalt/internal/preview"
	"github.com/hejw/basalt/internal/rpc"
)

type server struct {
	preview      *preview.Gateway
	wake         chan struct{}
	nextDeadline func(context.Context) (time.Duration, error)
	reportsMu    sync.Mutex
	reports      map[string]nodeReport
	health       func(context.Context) error
	pools        *poolManager
	bindCancels  sync.Map // task ID -> context.CancelFunc for an active warm import
	cfg          ServerConfig
	store        taskStore
	clients      map[string]*http.Client
	locks        keylock.Gates
}

func RunServer(ctx context.Context, cfg ServerConfig, db *sql.DB, databaseURL ...string) error {
	if cfg.Listen == "" || len(cfg.Workers) == 0 || len(cfg.Credentials)+len(cfg.IdentityProxies) == 0 {
		return errors.New("server requires a listen address, workers and an identity mapping")
	}
	if err := cfg.PolicyCeiling.Normalize(); err != nil {
		return err
	}
	for hash, p := range cfg.Credentials {
		b, err := hex.DecodeString(hash)
		if err != nil || len(b) != 32 || !p.valid() || len(p.Permissions) == 0 {
			return errors.New("invalid credential digest or principal")
		}
	}
	for _, proxy := range cfg.IdentityProxies {
		if proxy == "" || proxy == controllerName {
			return errors.New("use a distinct identity proxy certificate")
		}
		if _, ok := cfg.Workers[proxy]; ok {
			return errors.New("worker cannot attest user identities")
		}
	}
	l := &cfg.Limits
	if l.User == 0 {
		l.User = 4
	}
	if l.Tenant == 0 {
		l.Tenant = 16
	}
	if l.Queue == 0 {
		l.Queue = 128
	}
	if l.IdleSeconds == 0 {
		l.IdleSeconds = 1800
	}
	if l.User < 1 || l.Tenant < 1 || l.Queue < 1 || l.IdleSeconds < -1 {
		return errors.New("invalid admission limits")
	}
	t, err := cfg.TLS.config()
	if err != nil {
		return err
	}
	t.ClientAuth = tls.VerifyClientCertIfGiven
	s := &server{wake: make(chan struct{}, 1), health: db.PingContext, cfg: cfg, clients: map[string]*http.Client{}}
	if cfg.Preview != nil {
		s.preview, err = preview.Open(*cfg.Preview)
		if err != nil {
			return err
		}
	}
	storage := store{changed: s.notify, db: db, limits: *l}
	for id, addr := range cfg.Workers {
		if !endpoint(addr) || !validWorker(id) {
			return fmt.Errorf("invalid worker %q", id)
		}
		s.clients[id] = client(t, id)
		defer s.clients[id].CloseIdleConnections()
		storage.workers = append(storage.workers, id)
	}

	s.store = storage
	s.nextDeadline = storage.nextDeadline
	db.SetMaxOpenConns(24)
	if err := initializeSchema(ctx, db); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if len(databaseURL) > 0 {
		if err := s.listenChanges(ctx, db, databaseURL[0]); err != nil {
			return err
		}
	}
	var election leadership
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		election.run(ctx, db, s)
	}()
	err = serve(ctx, cfg.Listen, t, election.handler(s.routes()))
	cancel()
	<-finished
	return err
}

func (s *server) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

type nodeReport struct {
	report Report
	seen   time.Time
}

func (s *server) reportChanged(id string, report Report) bool {
	s.reportsMu.Lock()
	defer s.reportsMu.Unlock()
	if s.reports == nil {
		s.reports = make(map[string]nodeReport)
	}
	previous := s.reports[id]
	report.AvailableMemory = 0 // placement uses allocatable resources and reservations.
	slices.Sort(report.Live)
	now := time.Now()
	s.reports[id] = nodeReport{report, now}
	return now.Sub(previous.seen) >= offlineAfter || !reflect.DeepEqual(previous.report, report)
}

const maxConcurrentReconciles = 8
const rescanInterval = 15 * time.Second

func (s *server) loop(ctx context.Context, checkSession func(context.Context) error) error {
	timer := time.NewTimer(rescanInterval)
	defer timer.Stop()
	type retry struct {
		observation dueTask
		at          time.Time
	}
	retryAt := make(map[string]retry)
	inFlight := make(map[string]bool)
	finished := make(chan retry, maxConcurrentReconciles)
	last := ""
	var active sync.WaitGroup
	defer active.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for ctx.Err() == nil {
		if err := checkSession(ctx); err != nil {
			return fmt.Errorf("control service lost its database session: %w", err)
		}
		if s.pools != nil {
			if err := s.pools.maintain(ctx); err != nil {
				log.Printf("warm pool reconciliation: %v", err)
			}
		}
		for ctx.Err() == nil {
			ok, err := s.store.place(ctx)
			if err != nil {
				log.Printf("sandbox placement: %v", err)
				break
			}
			if !ok {
				break
			}
		}
		ids, err := s.store.due(ctx)
		if err != nil {
			log.Printf("sandbox reconciliation: %v", err)
		}
		delay := rescanInterval
		if s.nextDeadline != nil {
			if until, e := s.nextDeadline(ctx); e == nil {
				delay = min(delay, until)
			}
		}
		now := time.Now()
		for id, when := range retryAt {
			if !when.at.After(now) {
				delete(retryAt, id)
			}
		}
		start := slices.IndexFunc(ids, func(t dueTask) bool { return t.id == last }) + 1
		for offset := range len(ids) {
			task := ids[(start+offset)%len(ids)]
			id := task.id
			if len(inFlight) == maxConcurrentReconciles {
				break
			}
			if inFlight[id] {
				continue
			}
			if next, found := retryAt[id]; found && next.observation == task {
				delay = min(delay, next.at.Sub(now))
				continue
			}
			release, ok := s.locks.Enter(ctx, id, false)
			if !ok {
				continue
			}
			// Repeated observations of the same pending state get a short
			// retry delay. Finishing a slot still admits other tasks immediately.
			last = id
			inFlight[id] = true
			active.Add(1)
			go func() {
				defer active.Done()
				defer func() {
					finished <- retry{task, time.Now().Add(1500 * time.Millisecond)}
				}()
				defer release()
				defer observeReconcile()()
				if err := s.reconcile(ctx, id); err != nil && ctx.Err() == nil {
					log.Printf("sandbox %s: %v", id, err)
				}
			}()
		}
		timer.Reset(max(10*time.Millisecond, delay))
		select {
		case <-ctx.Done():
			return nil
		case done := <-finished:
			id := done.observation.id
			delete(inFlight, id)
			retryAt[id] = done
		case <-s.wake:
		case <-timer.C:
		}
	}
	return nil
}

func (s *server) rpc(ctx context.Context, t Task, op string, req rpc.Request) (observation, error) {
	c := s.clients[t.Node]
	if c == nil {
		return observation{}, errors.New("worker is not registered")
	}
	ctx, stop := context.WithTimeout(ctx, (rpc.MaxTimeout+180)*time.Second)
	defer stop()
	var out observation
	if tracecontext.Value(ctx) == "" {
		ctx = tracecontext.With(ctx, t.traceparent)
	}
	ctx, end := tracecontext.Start(ctx, "control."+op)
	defer end()
	err := post(ctx, c, s.cfg.Workers[t.Node]+"/internal/command", command{Op: op, Task: t, Tool: req}, &out)
	return out, err
}

func (s *server) reconcile(ctx context.Context, id string) error {
	t, err := s.store.task(ctx, id)
	if err != nil {
		return err
	}
	switch t.State {
	case taskstate.Pausing, taskstate.Resuming:
		return s.reconcileMemory(ctx, t)
	case taskstate.Paused:
		if t.Deleting {
			return s.store.transition(ctx, t, taskstate.Removing, "")
		}
		return nil
	case forkState:
		return s.reconcileFork(ctx, t)
	case taskstate.Failed:
		if !t.Deleting || t.ForkParent == "" || t.Provisioned {
			return nil
		}
		o, err := s.rpc(ctx, t, opStatus, rpc.Request{})
		if err != nil {
			return err
		}
		switch o.State {
		case taskstate.Absent, taskstate.Stopped:
			t.Provisioned = o.State == taskstate.Stopped
			return s.store.transition(ctx, t, taskstate.Removing, "")
		case taskstate.Running:
			t.Provisioned = true
			return s.store.transition(ctx, t, taskstate.Stopping, "")
		default:
			return fmt.Errorf("verify deleting fork child: %s %s", o.State, o.Error)
		}
	case bindingState:
		return s.reconcileClaim(ctx, t)
	case taskstate.Starting:
		return s.reconcileStarting(ctx, t)
	case taskstate.Running:
		return s.reconcileRunning(ctx, t)
	case taskstate.Recovery:
		return s.reconcileRecovery(ctx, t)
	case taskstate.Executing:
		if t.JobReceipt {
			return s.collectJob(ctx, t)
		}
		// The process holding the per-task gate handles normal completion. Seeing
		// this phase here means it stopped before persisting the result.
		return s.unknownJob(ctx, t)
	case taskstate.Stopping:
		o, err := s.rpc(ctx, t, opStop, rpc.Request{})
		if err != nil {
			return err
		}
		if o.State == taskstate.SyncPending {
			return fmt.Errorf("retry pending snapshot: %s", o.Error)
		}
		if o.State == taskstate.Stopped {
			return s.stopped(ctx, t, o.Error)
		}
		return s.store.transition(ctx, t, taskstate.Recovery, "stop needs verification: "+o.State+" "+o.Error)
	case taskstate.Removing:
		node, op, err := s.store.nextCleanup(ctx, t)
		if err != nil {
			return err
		}
		if op != "" {
			if node == "" {
				return nil
			} // Wait for a compatible holder to reconnect.
			assignment := t
			assignment.Node = node
			o, err := s.rpc(ctx, assignment, op, rpc.Request{})
			if err != nil {
				return err
			}
			if o.Error != "" || (op == opRemove && o.State != taskstate.Absent) {
				return fmt.Errorf("retire %s on %s: %s %s", t.ID, node, o.State, o.Error)
			}
			if t.Spec.backend() != "microvm" {
				return s.store.ackCleanup(ctx, t.ID, node, op)
			}
		}
		failed := !t.Provisioned && t.Failure != ""
		t.Provisioned = false
		if t.Deleting {
			return s.store.transition(ctx, t, taskstate.Deleted, "")
		}
		if failed {
			return s.store.transition(ctx, t, taskstate.Failed, t.Failure)
		}
		return s.store.transition(ctx, t, taskstate.Completed, t.Failure)
	}
	return nil
}

func (s *server) stopped(ctx context.Context, t Task, reason string) error {
	if t.Spec.Kind == "job" && t.Result == nil {
		if reason == "" {
			reason = "job stopped before a result was recorded"
		}
		t.Result = &rpc.Result{Error: reason}
	}
	if t.Deleting || t.Spec.Kind != "session" {
		return s.store.transition(ctx, t, taskstate.Removing, reason)
	}
	return s.store.transition(ctx, t, taskstate.Stopped, reason)
}

func (s *server) unknownJob(ctx context.Context, t Task) error {
	t.Result = &rpc.Result{OutcomeUnknown: true, Error: "command outcome unknown; execution was not replayed"}
	return s.store.transition(ctx, t, taskstate.Stopping, t.Result.Error)
}

func (s *server) executeJob(ctx context.Context, t Task) error {
	offer, err := s.taskOffer(ctx, t)
	if err != nil {
		return err
	}
	t.JobReceipt = offer.JobReceipts
	if err := s.store.transition(ctx, t, taskstate.Executing, ""); err != nil {
		return err
	}
	t.State = taskstate.Executing
	return s.collectJob(ctx, t)
}

func (s *server) collectJob(ctx context.Context, t Task) error {
	op := opCall
	if t.JobReceipt {
		op = opJob
	}
	o, err := s.rpc(ctx, t, op, rpc.Request{Op: rpc.OpExec, Args: t.Spec.Args, Timeout: t.Spec.Timeout})
	if err != nil || o.Result == nil {
		if t.JobReceipt {
			if err != nil {
				return err
			}
			return fmt.Errorf("awaiting worker job receipt: %s", o.Error)
		}
		// Both transport errors and a guest losing its reply can follow command execution.
		return s.unknownJob(ctx, t)
	}
	t.Result = o.Result
	if err = s.store.touch(ctx, t.ID, t.Result.ExitCode == 0 && !t.Result.TimedOut); err != nil {
		return err
	}
	return s.store.transition(ctx, t, taskstate.Stopping, "")
}

func (s *server) reconcileStarting(ctx context.Context, t Task) error {
	if t.Deleting {
		return s.store.transition(ctx, t, taskstate.Recovery, "delete requested during startup")
	}
	o, err := s.rpc(ctx, t, opStart, rpc.Request{})
	if err != nil {
		return err
	} // Retry only this assignment.
	t.DiskMS, t.BootMS = o.DiskMS, o.BootMS
	if o.State == taskstate.Running && o.Error == "" {
		t.Provisioned = true
		return s.store.transition(ctx, t, taskstate.Running, "")
	}
	switch o.State {
	case taskstate.Created:
		if o.Error != "" {
			return s.store.transition(ctx, t, taskstate.Removing, o.Error)
		}
		return nil // Resume an interrupted start on the assigned node.
	case taskstate.SyncPending:
		return s.store.transition(ctx, t, taskstate.Stopping, o.Error)
	case taskstate.Absent:
		if !t.Provisioned {
			if t.Spec.backend() != "microvm" {
				return s.store.transition(ctx, t, taskstate.Removing, o.Error)
			}
			return s.store.transition(ctx, t, taskstate.Failed, o.Error)
		}
	case taskstate.Stopped:
		t.Provisioned = true
		return s.stopped(ctx, t, o.Error)
	}
	return s.store.transition(ctx, t, taskstate.Recovery, o.Error)
}

func (s *server) reconcileRunning(ctx context.Context, t Task) error {
	if t.Deleting {
		return s.store.transition(ctx, t, taskstate.Stopping, "")
	}
	if t.Spec.Kind == "job" {
		return s.executeJob(ctx, t)
	}
	idle, err := s.store.idle(ctx, t.ID)
	if err != nil {
		return err
	}
	if idle {
		return s.store.transition(ctx, t, taskstate.Stopping, "")
	}

	o, err := s.rpc(ctx, t, opStatus, rpc.Request{})
	if err != nil {
		return err
	}
	switch o.State {
	case taskstate.Running:
		return nil
	case taskstate.Paused:
		t.Provisioned = true
		if t.Deleting {
			return s.store.transition(ctx, t, taskstate.Removing, t.Failure)
		}
		return s.store.transition(ctx, t, taskstate.Paused, "")
	case taskstate.Stopped:
		t.Provisioned = true
		return s.stopped(ctx, t, o.Error)
	default:
		return s.store.transition(ctx, t, taskstate.Recovery, "worker could not confirm a live sandbox: "+o.State+" "+o.Error)
	}
}

func (s *server) reconcileRecovery(ctx context.Context, t Task) error {
	o, err := s.rpc(ctx, t, opStatus, rpc.Request{})
	if err != nil {
		return err
	}
	switch o.State {
	case taskstate.Created:
		if t.Deleting || t.RecoveryFrom == taskstate.Removing || t.RecoveryFrom == taskstate.Stopping {
			return s.store.transition(ctx, t, taskstate.Removing, t.Failure)
		}
		return s.store.transition(ctx, t, taskstate.Starting, "")
	case taskstate.SyncPending:
		return s.store.transition(ctx, t, taskstate.Stopping, o.Error)
	case taskstate.Running:
		t.Provisioned = true
		if t.Deleting || t.Result != nil || t.RecoveryFrom == taskstate.Stopping || t.RecoveryFrom == taskstate.Removing {
			return s.store.transition(ctx, t, taskstate.Stopping, t.Failure)
		}
		return s.store.transition(ctx, t, taskstate.Running, "")
	case taskstate.Paused:
		t.Provisioned = true
		if t.Deleting || t.RecoveryFrom == taskstate.Removing {
			return s.store.transition(ctx, t, taskstate.Removing, t.Failure)
		}
		return s.store.transition(ctx, t, taskstate.Paused, "")
	case taskstate.Stopped:
		t.Provisioned = true
		return s.stopped(ctx, t, o.Error)
	case taskstate.Absent:
		if t.Deleting || t.RecoveryFrom == taskstate.Removing {
			return s.store.transition(ctx, t, taskstate.Removing, t.Failure)
		}
		if t.RecoveryFrom == taskstate.Starting {
			return s.store.transition(ctx, t, taskstate.Starting, t.Failure)
		}
	}
	return nil
}
