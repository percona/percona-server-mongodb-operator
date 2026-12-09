package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
)

func TestVolumeProjection(t *testing.T) {
	t.Parallel()

	objectName := "test-object"
	localObj := corev1.LocalObjectReference{
		Name: objectName,
	}
	testCases := []struct {
		description  string
		volumeSource VolumeSourceType
		expected     corev1.VolumeProjection
	}{
		{
			description:  "VolumeSourceConfigMap",
			volumeSource: VolumeSourceConfigMap,
			expected: corev1.VolumeProjection{
				ConfigMap: &corev1.ConfigMapProjection{
					LocalObjectReference: localObj,
					Optional:             new(true),
				},
			},
		},
		{
			description:  "VolumeSourceSecret",
			volumeSource: VolumeSourceSecret,
			expected: corev1.VolumeProjection{
				Secret: &corev1.SecretProjection{
					LocalObjectReference: localObj,
					Optional:             new(true),
				},
			},
		},
		{
			description:  "VolumeSourceNone",
			volumeSource: VolumeSourceNone,
			expected:     corev1.VolumeProjection{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			assert.Equal(t, tc.expected, tc.volumeSource.VolumeProjection(objectName))
		})
	}
}

func TestReadOnlyRootFilesystem(t *testing.T) {
	t.Parallel()

	readOnly := func(v bool) *corev1.SecurityContext {
		return &corev1.SecurityContext{ReadOnlyRootFilesystem: &v}
	}

	tests := map[string]struct {
		sc   *corev1.SecurityContext
		want bool
	}{
		"nil context":      {sc: nil, want: false},
		"nil flag":         {sc: &corev1.SecurityContext{}, want: false},
		"explicitly false": {sc: readOnly(false), want: false},
		"explicitly true":  {sc: readOnly(true), want: true},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, ReadOnlyRootFilesystem(tt.sc))
		})
	}
}

func TestAddTmpVolume(t *testing.T) {
	t.Parallel()

	tmp := corev1.Volume{Name: TmpVolumeName, EmptyDir: &corev1.EmptyDirVolumeSource{}}
	other := corev1.Volume{Name: "ssl"}

	assert.Equal(t, []corev1.Volume{other, tmp}, AddTmpVolume([]corev1.Volume{other}))
	// a second caller in the same pod must not add a duplicate volume name,
	// which the API server rejects
	assert.Equal(t, []corev1.Volume{other, tmp}, AddTmpVolume(AddTmpVolume([]corev1.Volume{other})))
}
