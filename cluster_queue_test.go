package main

import (
	"context"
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
