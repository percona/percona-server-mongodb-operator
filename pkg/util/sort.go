package util

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

func PodOrdinal(podName string) (int, bool) {
	idx := strings.LastIndex(podName, "-")
	if idx < 0 {
		return -1, false
	}
	ordinal, err := strconv.Atoi(podName[idx+1:])
	if err != nil || ordinal < 0 {
		return -1, false
	}
	return ordinal, true
}

func SortPodsByOrdinalAsc(pods []corev1.Pod) {
	slices.SortFunc(pods, compareByOrdinal)
}

func SortPodsByOrdinalDesc(pods []corev1.Pod) {
	slices.SortFunc(pods, func(a, b corev1.Pod) int { return compareByOrdinal(b, a) })
}

func compareByOrdinal(a, b corev1.Pod) int {
	oa, _ := PodOrdinal(a.Name)
	ob, _ := PodOrdinal(b.Name)
	return cmp.Or(cmp.Compare(oa, ob), strings.Compare(a.Name, b.Name))
}
