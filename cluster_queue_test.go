package main

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"testing"
	"time"
)

type queueTestAPI struct {
	started chan<- int
	finish  map[int]chan struct{}
}

func (api queueTestAPI) guests(context.Context) ([]Guest, error) {
	guests := make([]Guest, 0, len(api.finish))
	for id := range api.finish {
		guests = append(guests, Guest{ID: id, Node: "pve", Type: "qemu"})
	}
	return guests, nil
}

func (queueTestAPI) storages(context.Context, string) ([]Storage, error) {
	return []Storage{{ID: "pbs", Type: "pbs", Shared: true}}, nil
}

func (api queueTestAPI) start(ctx context.Context, _ string, id int, _ string) (string, error) {
	select {
	case api.started <- id:
		return strconv.Itoa(id), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (api queueTestAPI) status(ctx context.Context, _, upid string) (TaskStatus, error) {
	id, err := strconv.Atoi(upid)
	if err != nil {
		return TaskStatus{}, err
	}
	select {
	case <-api.finish[id]:
		return TaskStatus{Status: "stopped", Exit: "OK"}, nil
	case <-ctx.Done():
		return TaskStatus{}, ctx.Err()
	}
}

func (queueTestAPI) logs(context.Context, string, string, int) ([]LogLine, error) {
	return nil, nil
}

func TestClusterQueuesRunInParallelAndPreserveLocalOrder(t *testing.T) {
	started := make(chan int, 4)
	finish := map[int]chan struct{}{
		101: make(chan struct{}), 102: make(chan struct{}), 103: make(chan struct{}), 201: make(chan struct{}),
	}
	worker := testRunner(t, nil)
	worker.clusters = map[string]backupAPI{
		"a": queueTestAPI{started, map[int]chan struct{}{101: finish[101], 102: finish[102], 103: finish[103]}},
		"b": queueTestAPI{started, map[int]chan struct{}{201: finish[201]}},
	}
	worker.wake = make(chan struct{}, 1)

	batch := func(id, cluster string, vmids ...int) Plan {
		plan := Plan{ID: id, Cluster: cluster, Storage: "pbs", StorageType: "pbs"}
		for _, vmid := range vmids {
			plan.Guests = append(plan.Guests, Guest{ID: vmid, Node: "pve", Type: "qemu"})
		}
		return plan
	}
	now := time.Now().UTC()
	first, second, other := batch("first", "a", 101, 102), batch("second", "a", 103), batch("other", "b", 201)
	worker.change(func(s *State) error {
		s.Runs = []Run{newRun(first, now, true), newRun(second, now, true), newRun(other, now, true)}
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.loop(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	takeStart := func() int {
		t.Helper()
		select {
		case id := <-started:
			return id
		case <-ctx.Done():
			t.Fatal("timed out waiting for a backup to start")
			return 0
		}
	}

	// Both clusters must reach their first task while all task completions are blocked.
	x, y := takeStart(), takeStart()
	if !(x == 101 && y == 201 || x == 201 && y == 101) {
		t.Fatalf("first two starts = %d, %d; want 101 and 201", x, y)
	}
	state := worker.store.snapshot()
	if state.Runs[1].State != queued {
		t.Fatal("the second plan of cluster a advanced before the first finished")
	}
	close(finish[101])
	if got := takeStart(); got != 102 {
		t.Fatalf("next task = %d; want second guest of first plan (102)", got)
	}
	close(finish[102])
	if got := takeStart(); got != 103 {
		t.Fatalf("next task = %d; want first guest of second plan (103)", got)
	}
	close(finish[103])
	close(finish[201])
}

func TestCancelActiveRunFinishesCurrentGuestAndSurvivesRestart(t *testing.T) {
	started := make(chan int, 2)
	finish := make(chan struct{})
	api := queueTestAPI{started: started, finish: map[int]chan struct{}{101: finish, 102: make(chan struct{})}}
	worker := testRunner(t, api)
	worker.mailer = &smtpMailer{}
	a := &app{runner: worker}
	cookie := testLogin(t, a)
	plan := Plan{Cluster: "test", Storage: "pbs", StorageType: "pbs", Guests: []Guest{
		{ID: 101, Type: "qemu"}, {ID: 102, Type: "qemu"},
	}}
	job := newRun(plan, time.Now(), false)
	worker.change(func(state *State) error { state.Runs = append(state.Runs, job); return nil })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.execute(ctx, job)
	}()
	defer func() { cancel(); <-done }()
	select {
	case id := <-started:
		if id != 101 {
			t.Fatalf("first backup = %d", id)
		}
	case <-ctx.Done():
		t.Fatal("first backup did not start")
	}
	testRequest(t, a, cookie, "POST", "/api/runs/"+job.ID+"/cancel", "{}", 200)
	testRequest(t, a, cookie, "POST", "/api/runs/"+job.ID+"/cancel", "{}", 200)
	persisted, err := os.ReadFile(worker.store.path)
	if err != nil {
		t.Fatal(err)
	}
	var saved State
	if err := json.Unmarshal(persisted, &saved); err != nil {
		t.Fatal(err)
	}
	pendingStop := saved.run(job.ID)
	if !pendingStop.CancelRequested || pendingStop.State != running || pendingStop.Steps[1].State != pending {
		t.Fatalf("cancel request changed active backup unexpectedly: %+v", pendingStop)
	}
	cancel()
	<-done

	// Simulate resuming the persisted in-flight Proxmox task after a daemon restart.
	resumedState := worker.store.snapshot()
	resumed := resumedState.run(job.ID)
	if resumed.Steps[0].State != running {
		t.Fatalf("expected persisted Proxmox task, got %+v", resumed.Steps[0])
	}
	close(finish)
	resumeCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	worker.execute(resumeCtx, *resumed)
	state := worker.store.snapshot()
	result := state.run(job.ID)
	if result.State != cancelled || result.Steps[0].State != success || result.Steps[1].State != skipped ||
		result.Notice != nil || result.EmailNotice != nil {
		t.Fatalf("unexpected result after cancellation: %+v", result)
	}
	select {
	case id := <-started:
		t.Fatalf("backup %d started after the cancel request", id)
	default:
	}
}
