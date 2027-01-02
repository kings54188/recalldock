package cloudstore

import (
	"testing"
)

func TestDashboardReadModelDoesNotCacheStaleBuildDuringInvalidation(t *testing.T) {
	cs := &CloudStore{}
	started := make(chan struct{})
	release := make(chan struct{})
	loadCalls := 0
	cs.dashboardReadModelLoad = func() (dashboardReadModel, error) {
		loadCalls++
		if loadCalls == 1 {
			close(started)
			<-release
			return dashboardReadModel{projects: []DashboardProjectRow{{Project: "stale", Chunks: 1}}}, nil
		}
		return dashboardReadModel{projects: []DashboardProjectRow{{Project: "fresh", Chunks: 1}}}, nil
	}

	type result struct {
		rows []DashboardProjectRow
		err  error
	}
	done := make(chan result, 1)
	go func() {
		rows, err := cs.ListProjects("")
		done <- result{rows: rows, err: err}
	}()

	<-started
	cs.invalidateDashboardReadModel()
	close(release)

	res := <-done
	if res.err != nil {
		t.Fatalf("ListProjects: %v", res.err)
	}
	if len(res.rows) != 1 || res.rows[0].Project != "fresh" {
		t.Fatalf("got rows %+v, want freshly rebuilt model", res.rows)
	}
	if loadCalls != 2 {
		t.Fatalf("loadCalls = %d, want 2 (stale build discarded)", loadCalls)
	}
	again, err := cs.ListProjects("")
	if err != nil || len(again) != 1 || again[0].Project != "fresh" {
		t.Fatalf("cached fresh model not reused: rows=%+v err=%v", again, err)
	}
	if loadCalls != 2 {
		t.Fatalf("loadCalls = %d after cached read, want 2", loadCalls)
	}
}
