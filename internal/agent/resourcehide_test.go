package agent

import (
	"slices"
	"testing"
)

func TestParseCPUMask(t *testing.T) {
	got, err := parseCPUMask("cpuset 1 mask: 1, 4, 7\ncpuset 1 domain policy: first-touch mask: 0\n")
	if err != nil || !slices.Equal(got, []int{1, 4, 7}) {
		t.Fatalf("host mask: got %v, %v", got, err)
	}
	if got, err := parseCPUMask("jail 5 mask: 3\n"); err != nil || !slices.Equal(got, []int{3}) {
		t.Fatalf("jail mask: got %v, %v", got, err)
	}
	for _, bad := range []string{"cpuset 1 mask: 1, 1\n", "cpuset 1 mask: \n", "no mask here\n"} {
		if _, err := parseCPUMask(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestLeastLoadedCPUs(t *testing.T) {
	host := []int{1, 4, 7}
	for _, tc := range []struct {
		load map[int]float64
		cpu  float64
		want []int
	}{
		{nil, 0.5, []int{1}},
		{map[int]float64{1: 0.5}, 0.5, []int{4}},
		{map[int]float64{1: 0.5, 4: 0.25}, 1.5, []int{4, 7}},
		{map[int]float64{1: 0.1, 4: 2, 7: 0.1}, 2, []int{1, 7}},
		{nil, 3, []int{1, 4, 7}},
		{nil, 3.5, nil},
	} {
		got, err := leastLoadedCPUs(host, tc.load, tc.cpu)
		if !slices.Equal(got, tc.want) || (err != nil) != (tc.want == nil) {
			t.Errorf("%g CPUs with load %v: got %v, %v, want %v", tc.cpu, tc.load, got, err, tc.want)
		}
	}

	// CPU 0 is spared on hosts with more than one CPU, unless a jail needs all of them.
	for _, tc := range []struct {
		host []int
		load map[int]float64
		cpu  float64
		want []int
	}{
		{[]int{0, 1, 2, 3}, nil, 1, []int{1}},
		{[]int{0, 1, 2, 3}, map[int]float64{1: 2, 2: 2, 3: 2}, 1, []int{1}},
		{[]int{0, 1, 2, 3}, nil, 3, []int{1, 2, 3}},
		{[]int{0, 1, 2, 3}, nil, 4, []int{0, 1, 2, 3}},
		{[]int{0, 1}, map[int]float64{1: 1}, 0.5, []int{1}},
		{[]int{0, 1}, nil, 2, []int{0, 1}},
		{[]int{0}, nil, 0.5, []int{0}},
		{[]int{1, 4, 7}, nil, 1, []int{1}},
	} {
		got, err := leastLoadedCPUs(tc.host, tc.load, tc.cpu)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%g CPUs on %v with load %v: got %v, %v, want %v", tc.cpu, tc.host, tc.load, got, err, tc.want)
		}
	}
}
