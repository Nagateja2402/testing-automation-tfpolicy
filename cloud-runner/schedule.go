package main

import (
	"encoding/json"
	"os"
	"sort"

	"cloud-runner/internal/runner"
	"cloud-runner/internal/testcase"
)

// durationsFile stores per-test cloud durations (seconds) from previous runs,
// used to schedule the longest tests first so the suite has no long tail.
const durationsFile = "cloud_durations.json"

func loadDurations(path string) map[string]float64 {
	out := map[string]float64{}
	b, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return map[string]float64{}
	}
	return out
}

// orderLongestFirst sorts cases by previous duration, descending. Tests with no
// history go first: their cost is unknown, so starting them early is safest.
func orderLongestFirst(cases []testcase.TestCase, prev map[string]float64) {
	sort.SliceStable(cases, func(i, j int) bool {
		di, okI := prev[cases[i].ID]
		dj, okJ := prev[cases[j].ID]
		if okI != okJ {
			return !okI
		}
		return di > dj
	})
}

// saveDurations merges this run's successful durations into prev and writes it.
// Errored tests are skipped so a timeout does not skew future ordering.
func saveDurations(path string, prev map[string]float64, results []*runner.TestResult) {
	for _, r := range results {
		if r.FatalErr == nil && r.Duration > 0 {
			prev[r.TestID] = r.Duration.Seconds()
		}
	}
	b, err := json.MarshalIndent(prev, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(path, b, 0o644)
}
