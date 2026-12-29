package util

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
)

func TestPodOrdinal(t *testing.T) {
	tests := map[string]struct {
		podName string
		want    int
		wantOK  bool
	}{
		"base":          {podName: "cluster1-rs0-0", want: 0, wantOK: true},
		"double digit":  {podName: "cluster1-rs0-10", want: 10, wantOK: true},
		"custom group":  {podName: "cluster1-rs0-hot-7", want: 7, wantOK: true},
		"no ordinal":    {podName: "cluster1-rs0", want: -1},
		"trailing dash": {podName: "cluster1-rs0-", want: -1},
		"no dash":       {podName: "pod", want: -1},
		"empty":         {podName: "", want: -1},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := PodOrdinal(tt.podName)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSortPodsByOrdinal(t *testing.T) {
	tests := map[string]struct {
		in       []string
		sort     func([]corev1.Pod)
		wantPods []string
	}{
		"ascending is numeric, not lexical": {
			in:       []string{"rs0-10", "rs0-2", "rs0-0", "rs0-1"},
			sort:     SortPodsByOrdinalAsc,
			wantPods: []string{"rs0-0", "rs0-1", "rs0-2", "rs0-10"},
		},
		"descending is numeric, not lexical": {
			in:       []string{"rs0-1", "rs0-10", "rs0-0", "rs0-2"},
			sort:     SortPodsByOrdinalDesc,
			wantPods: []string{"rs0-10", "rs0-2", "rs0-1", "rs0-0"},
		},
		"pods without an ordinal sort first ascending": {
			in:       []string{"rs0-1", "rs0-x", "rs0-0"},
			sort:     SortPodsByOrdinalAsc,
			wantPods: []string{"rs0-x", "rs0-0", "rs0-1"},
		},
		"equal ordinals fall back to the name": {
			in:       []string{"rs0-hot-0", "rs0-cold-0", "rs0-1"},
			sort:     SortPodsByOrdinalAsc,
			wantPods: []string{"rs0-cold-0", "rs0-hot-0", "rs0-1"},
		},
		"empty": {
			sort: SortPodsByOrdinalAsc,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var pods []corev1.Pod
			for _, n := range tt.in {
				pods = append(pods, corev1.Pod{Name: n})
			}

			tt.sort(pods)

			var got []string
			for i := range pods {
				got = append(got, pods[i].Name)
			}
			assert.Equal(t, tt.wantPods, got)
		})
	}
}
