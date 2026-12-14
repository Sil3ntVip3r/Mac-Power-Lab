package server

import (
	"context"
	"math"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/benchmark"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/config"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
)

func TestAdmissionBeforeMonitor(t *testing.T) {
	m := &fakeEngineMonitor{}
	b := newFakeEngineBenchmark()
	e := newEngine(config.Config{}, testEngineDependencies(func() (monitor, error) { return m, nil }, b))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := e.StartBenchmark(ctx, "cpu", 500*time.Millisecond)
	if stopErr := e.StopMonitor(ctx); stopErr != nil {
		t.Fatal(stopErr)
	}
	if err == nil || m.started != 0 || e.nextRunID != 0 || b.runs.Load() != 0 {
		t.Fatalf("start error=%v starts=%d reservations=%d runs=%d", err, m.started, e.nextRunID, b.runs.Load())
	}
}

type completedBenchmark struct {
	*fakeEngineBenchmark
}

func (b completedBenchmark) Run(_ context.Context, plan benchmark.Plan, _ benchmark.Options) error {
	b.runs.Add(1)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.status = model.BenchmarkProgress{Plan: plan.Name, Status: "complete"}
	return nil
}

func TestAdmissionHTTP(t *testing.T) {
	m := &fakeEngineMonitor{}
	b := completedBenchmark{newFakeEngineBenchmark()}
	e := newEngine(config.Config{}, testEngineDependencies(func() (monitor, error) { return m, nil }, b))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer func() {
		if err := e.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	post := func(body string, want int) {
		w := httptest.NewRecorder()
		e.handleBenchmarkStart(w, httptest.NewRequest("POST", "/benchmark/start", strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%.120s: %d %.120s", body, w.Code, w.Body.String())
		}
	}
	largeExponent := strings.Repeat("9", 4096)
	reject := func() {
		before := e.Status().Benchmark
		starts, reservations, runs := m.started, e.nextRunID, b.runs.Load()
		check := func(body string) {
			t.Helper()
			post(body, 400)
			if m.started != starts || e.nextRunID != reservations || b.runs.Load() != runs ||
				e.benchmarkReserved() || !reflect.DeepEqual(before, e.Status().Benchmark) {
				t.Fatalf("rejection changed state for %.120s: starts=%d reservations=%d runs=%d", body, m.started, e.nextRunID, b.runs.Load())
			}
		}
		for _, token := range []string{"1e-400", "-1e-400", "2.5E-999", "1e-" + largeExponent, "1e+" + largeExponent, `"1"`} {
			check(`{"name":"cpu","duration_seconds":` + token + `}`)
			check(`{"name":"custom","custom":{"cpu":true,"workload_seconds":` + token + `}}`)
			for _, field := range []string{"baseline_seconds", "cooldown_seconds"} {
				check(`{"name":"custom","custom":{"cpu":true,"workload_seconds":1,"` + field + `":` + token + `}}`)
			}
		}
		for _, body := range []string{
			`{"name":"cpu","unknown":1}`,
			`{"name":"custom","custom":{"cpu":true,"workload_seconds":1,"unknown":1}}`,
			`{"name":"cpu"} {}`,
			`{"name":"cpu"}` + strings.Repeat(" ", maxRequestBody),
			`{"name":"custom","custom":{"cpu":true,"workload_seconds":null}}`,
			`{"name":"custom","custom":{"cpu":true,"workload_seconds":0e-400}}`,
			`{"name":"custom","custom":{"cpu":true,"workload_seconds":0.5}}`,
			`{"name":"cpu","duration_seconds":0.5}`,
			`{"name":"cpu","duration_seconds":1e-12}`,
			`{"name":"cpu","duration_seconds":86400.1}`,
			`{"name":"cpu","duration_seconds":1e999}`,
			`{"name":"custom","custom":{"cpu":true,"workload_seconds":1,"baseline_seconds":0.5}}`,
			`{"name":"custom","custom":{"cpu":true,"workload_seconds":1,"cooldown_seconds":0.5}}`,
			`{"name":"custom","custom":{"memory":true,"workload_seconds":1,"memory_mb":64}}`,
		} {
			check(body)
		}
	}
	reject()
	if m.started != 0 || e.nextRunID != 0 || b.runs.Load() != 0 {
		t.Fatal("invalid request started work")
	}
	accepted := []string{
		`{"name":"cpu","duration_seconds":0.0}`,
		`{"name":"cpu","duration_seconds":-0}`,
		`{"name":"cpu","duration_seconds":0e-400}`,
		`{"name":"cpu","duration_seconds":-0.0E+400}`,
		`{"name":"cpu","duration_seconds":null}`,
		`{"name":"cpu","duration_seconds":0e-` + largeExponent + `}`,
		`{"name":"custom","custom":{"cpu":true,"workload_seconds":1}}`,
		`{"name":"custom","custom":{"cpu":true,"workload_seconds":1,"baseline_seconds":null,"cooldown_seconds":null}}`,
		`{"name":"custom","custom":{"cpu":true,"workload_seconds":1,"baseline_seconds":-0e-400,"cooldown_seconds":0.0}}`,
		`{"name":"cpu"}`,
		`{"name":"cpu","duration_seconds":0}`,
		`{"name":"cpu","duration_seconds":1}`,
		`{"name":"cpu","duration_seconds":1.5}`,
		`{"name":"cpu","duration_seconds":86400}`,
		`{"name":"custom","custom":{"memory":true,"memory_mb":128,"workload_seconds":1.5,"baseline_seconds":1.25,"cooldown_seconds":3600}}`,
	}
	for _, body := range accepted {
		post(body, 200)
		if err := e.StopBenchmark(ctx); err != nil {
			t.Fatal(err)
		}
	}
	before := e.Status().Benchmark
	reject()
	if before.Status != "complete" || before.Plan != "custom" || !reflect.DeepEqual(before, e.Status().Benchmark) || m.started != 1 || e.nextRunID != uint64(len(accepted)) || b.runs.Load() != int64(len(accepted)) || e.benchmarkReserved() {
		t.Fatalf("starts=%d reservations=%d runs=%d status=%+v", m.started, e.nextRunID, b.runs.Load(), e.Status())
	}
}

func TestAdmissionSeconds(t *testing.T) {
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), math.MaxFloat64, -1, 1e-12, 0.5, 86401} {
		if validOptionalSeconds(v, 86400) {
			t.Errorf("accepted %g", v)
		}
		for _, r := range []CustomBenchmarkRequest{{WorkloadSeconds: v}, {WorkloadSeconds: 1, BaselineSeconds: v}, {WorkloadSeconds: 1, CooldownSeconds: v}} {
			if _, err := r.spec(); err == nil {
				t.Errorf("accepted %+v", r)
			}
		}
	}
}

func TestAdmissionConcurrentClose(t *testing.T) {
	m := &fakeEngineMonitor{}
	b := newFakeEngineBenchmark()
	e := newEngine(config.Config{}, testEngineDependencies(func() (monitor, error) { return m, nil }, b))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := e.StartMonitor(ctx); err != nil {
		t.Fatal(err)
	}
	plan := benchmark.QuickPlan()
	plan.Phases[len(plan.Phases)-1].MemoryMB = 64
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.startPlan(ctx, plan); err == nil {
				t.Error("invalid final phase accepted")
			}
		}()
	}
	err := e.Close(ctx)
	wg.Wait()
	if err != nil || m.started != 1 || m.stopped != 1 || e.nextRunID != 0 || b.runs.Load() != 0 || e.benchmarkReserved() {
		t.Fatalf("close=%v starts=%d stops=%d reservations=%d runs=%d", err, m.started, m.stopped, e.nextRunID, b.runs.Load())
	}
}

func TestAdmissionJSONUnderflow(t *testing.T) {
	for name, body := range map[string]string{
		"positive": `{"name":"cpu","duration_seconds":1e-400}`,
		"negative": `{"name":"cpu","duration_seconds":-1e-400}`,
		"baseline": `{"name":"custom","custom":{"cpu":true,"workload_seconds":1,"baseline_seconds":1e-400}}`,
		"cooldown": `{"name":"custom","custom":{"cpu":true,"workload_seconds":1,"cooldown_seconds":-1e-400}}`,
	} {
		t.Run(name, func(t *testing.T) {
			m := &fakeEngineMonitor{}
			b := completedBenchmark{newFakeEngineBenchmark()}
			e := newEngine(config.Config{}, testEngineDependencies(func() (monitor, error) { return m, nil }, b))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			w := httptest.NewRecorder()
			e.handleBenchmarkStart(w, httptest.NewRequest("POST", "/benchmark/start", strings.NewReader(body)))
			if err := e.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if w.Code != 400 || m.started != 0 || e.nextRunID != 0 || b.runs.Load() != 0 {
				t.Fatalf("HTTP %d starts=%d reservations=%d runs=%d", w.Code, m.started, e.nextRunID, b.runs.Load())
			}
		})
	}
}
