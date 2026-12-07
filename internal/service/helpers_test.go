package service

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"trialpharmacy/internal/domain"
	"trialpharmacy/internal/storage"
)

// testFixture wires a real SQLite store, controllable clock and configured
// study for end-to-end service tests.
type testFixture struct {
	t     *testing.T
	store *storage.Store
	svc   *Service
	clock *mockClock
	study *domain.Study
	dir   string
}

type mockClock struct {
	mu sync.Mutex
	t  time.Time
}

func (m *mockClock) now() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.t
}

func (m *mockClock) advance(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.t = m.t.Add(d)
}

func newFixture(t *testing.T) *testFixture {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	clk := &mockClock{t: time.Date(2026, 1, 10, 9, 0, 0, 0, time.UTC)}
	svc := New(store, "STUDY-X", clk.now)

	study := testStudy()
	if err := svc.ConfigureStudy(context.Background(), study, "tester"); err != nil {
		t.Fatalf("configure study: %v", err)
	}
	return &testFixture{t: t, store: store, svc: svc, clock: clk, study: study, dir: dir}
}

func testStudy() *domain.Study {
	return &domain.Study{
		Code:       "STUDY-X",
		Name:       "示例 III 期试验",
		Seed:       "deterministic-seed-2026",
		BlockSizes: []int{2, 4},
		Groups: []domain.Group{
			{Code: "A", Name: "试验药"},
			{Code: "B", Name: "对照药"},
		},
		AgeBands: []domain.AgeBand{
			{Code: "ADULT", Name: "18-64 岁", Min: 18, Max: 64},
			{Code: "ELDERLY", Name: "≥65 岁", Min: 65, Max: 200},
		},
		Sites: []domain.Site{
			{Code: "S01", Name: "北京中心"},
			{Code: "S02", Name: "上海中心"},
		},
		Visits: []domain.Visit{
			{Seq: 1, Code: "V1", Name: "基线/入组", Day: 0, WindowBefore: 0, WindowAfter: 1},
			{Seq: 2, Code: "V2", Name: "第 7 天访视", Day: 7, WindowBefore: 1, WindowAfter: 2},
			{Seq: 3, Code: "V3", Name: "第 14 天访视", Day: 14, WindowBefore: 1, WindowAfter: 2},
			{Seq: 4, Code: "V4", Name: "第 28 天访视", Day: 28, WindowBefore: 2, WindowAfter: 3},
		},
	}
}

// seedKits gives each arm ample stock at a site.
func (f *testFixture) seedKits(site string, n int) {
	t := f.t
	if n == 0 {
		return
	}
	a := make([]string, n)
	b := make([]string, n)
	for i := 0; i < n; i++ {
		a[i] = site + "-A-" + pad(i+1)
		b[i] = site + "-B-" + pad(i+1)
	}
	if _, err := f.svc.ReceiveKits(context.Background(), ReceiveKitsRequest{
		SiteCode: site, KitNos: a, GroupCode: "A", Actor: "supply",
	}); err != nil {
		t.Fatalf("seed A kits: %v", err)
	}
	if _, err := f.svc.ReceiveKits(context.Background(), ReceiveKitsRequest{
		SiteCode: site, KitNos: b, GroupCode: "B", Actor: "supply",
	}); err != nil {
		t.Fatalf("seed B kits: %v", err)
	}
}

func pad(n int) string {
	if n < 10 {
		return "00" + string(rune('0'+n))
	}
	// tests only need small numbers
	return "0" + string(rune('0'+n/10)) + string(rune('0'+n%10))
}

// dobForAge returns a DOB producing the requested age on the fixture clock date.
func dobForAge(age int, on time.Time) string {
	return time.Date(on.Year()-age, on.Month(), on.Day(), 0, 0, 0, 0, time.UTC).Format("2006-01-02")
}

func (f *testFixture) screen(site, screenNo string, age int) *domain.Subject {
	sub, err := f.svc.ScreenSubject(context.Background(), ScreenRequest{
		SiteCode: site, ScreenNo: screenNo, Initials: "ZS",
		DateOfBirth: dobForAge(age, f.clock.now()), Actor: "crc",
	})
	if err != nil {
		f.t.Fatalf("screen %s: %v", screenNo, err)
	}
	return sub
}

func (f *testFixture) enroll(site, screenNo string) *EnrollResult {
	res, err := f.svc.Enroll(context.Background(), EnrollRequest{
		SiteCode: site, ScreenNo: screenNo, Actor: "crc",
	})
	if err != nil {
		f.t.Fatalf("enroll %s: %v", screenNo, err)
	}
	return res
}
