package perconaservermongodb

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
)

func stoppedCronRegistry() CronRegistry {
	return CronRegistry{
		crons:             cron.New(),
		ensureVersionJobs: new(sync.Map),
		backupJobs:        new(sync.Map),
	}
}

type backupCreateErrorClient struct {
	client.Client
}

func (c backupCreateErrorClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*api.PerconaServerMongoDBBackup); ok {
		return errors.New("create backup failed")
	}
	return c.Client.Create(ctx, obj, opts...)
}

func TestMissedCronTick(t *testing.T) {
	t.Parallel()

	last := time.Date(2026, 7, 12, 1, 0, 0, 0, time.UTC)
	now := time.Date(2026, 7, 13, 1, 5, 0, 0, time.UTC)

	tests := []struct {
		name     string
		schedule string
		last     time.Time
		now      time.Time
		want     bool
	}{
		{name: "zero last", schedule: "0 1 * * *", want: false},
		{name: "missed daily 01:00", schedule: "0 1 * * *", last: last, now: now, want: true},
		{name: "already ran today", schedule: "0 1 * * *", last: time.Date(2026, 7, 13, 1, 0, 2, 0, time.UTC), now: now, want: false},
		{name: "still before next tick", schedule: "0 1 * * *", last: last, now: time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC), want: false},
		{name: "created just before its own tick", schedule: "0 1 * * *", last: time.Date(2026, 7, 13, 0, 59, 59, 0, time.UTC), now: now, want: false},
		{name: "created just before its own tick, next tick missed", schedule: "0 1 * * *", last: time.Date(2026, 7, 12, 0, 59, 59, 0, time.UTC), now: now, want: true},
		{name: "every minute, next tick missed", schedule: "* * * * *", last: last, now: last.Add(61 * time.Second), want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := missedCronTick(tt.schedule, tt.last, tt.now)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCatchUpMissedScheduledBackup(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 13, 1, 5, 0, 0, time.UTC)
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, api.SchemeBuilder.AddToScheme(scheme))

	cr := &api.PerconaServerMongoDB{
		Name: "cluster1", Namespace: "db",
		Spec: api.PerconaServerMongoDBSpec{
			CRVersion: "1.23.0",
			Backup: api.BackupSpec{
				Enabled: true,
			},
		},
	}
	task := api.BackupTaskSpec{
		Name:        "daily",
		Enabled:     true,
		Schedule:    "0 1 * * *",
		StorageName: "s3-us-west",
	}

	old := &api.PerconaServerMongoDBBackup{
		Name:              "cron-old",
		Namespace:         "db",
		CreationTimestamp: metav1.NewTime(time.Date(2026, 7, 12, 1, 0, 0, 0, time.UTC)),
		Labels:            naming.ScheduledBackupLabels(cr, &task),
		Spec: api.PerconaServerMongoDBBackupSpec{
			ClusterName: cr.Name,
			StorageName: task.StorageName,
		},
		Status: api.PerconaServerMongoDBBackupStatus{State: api.BackupStateReady},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr, old).Build()
	r := &ReconcilePerconaServerMongoDB{
		client: cl,
		scheme: scheme,
		crons:  stoppedCronRegistry(),
	}

	require.NoError(t, r.createOrUpdateBackupTaskAt(t.Context(), cr, task, now))

	list := api.PerconaServerMongoDBBackupList{}
	require.NoError(t, cl.List(t.Context(), &list, &client.ListOptions{Namespace: "db"}))
	assert.GreaterOrEqual(t, len(list.Items), 2, "expected a catch-up PerconaServerMongoDBBackup after a missed daily tick")
}

func TestCatchUpMissedScheduledBackupSkipsEarlyCreationTimestamp(t *testing.T) {
	t.Parallel()

	// The fake client returns timestamps in the local time zone.
	now := time.Date(2026, 7, 13, 12, 0, 0, 0, time.Local)
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, api.SchemeBuilder.AddToScheme(scheme))

	cr := &api.PerconaServerMongoDB{
		Name: "cluster1", Namespace: "db",
		Spec: api.PerconaServerMongoDBSpec{
			CRVersion: "1.23.0",
			Backup:    api.BackupSpec{Enabled: true},
		},
	}
	task := api.BackupTaskSpec{
		Name:        "daily",
		Enabled:     true,
		Schedule:    "0 1 * * *",
		StorageName: "s3-us-west",
	}
	latest := &api.PerconaServerMongoDBBackup{
		Name:              "cron-latest",
		Namespace:         "db",
		CreationTimestamp: metav1.NewTime(time.Date(2026, 7, 13, 0, 59, 59, 0, time.Local)),
		Labels:            naming.ScheduledBackupLabels(cr, &task),
		Spec: api.PerconaServerMongoDBBackupSpec{
			ClusterName: cr.Name,
			StorageName: task.StorageName,
		},
		Status: api.PerconaServerMongoDBBackupStatus{State: api.BackupStateReady},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr, latest).Build()
	r := &ReconcilePerconaServerMongoDB{
		client: cl,
		scheme: scheme,
		crons:  stoppedCronRegistry(),
	}

	require.NoError(t, r.createOrUpdateBackupTaskAt(t.Context(), cr, task, now))

	list := api.PerconaServerMongoDBBackupList{}
	require.NoError(t, cl.List(t.Context(), &list, &client.ListOptions{Namespace: "db"}))
	assert.Len(t, list.Items, 1, "the tick already has a backup, no catch-up expected")
}

func TestCatchUpMissedScheduledBackupSkipsFirstInstall(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 13, 1, 5, 0, 0, time.UTC)
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, api.SchemeBuilder.AddToScheme(scheme))

	cr := &api.PerconaServerMongoDB{
		Name: "cluster1", Namespace: "db",
		Spec: api.PerconaServerMongoDBSpec{
			CRVersion: "1.23.0",
			Backup:    api.BackupSpec{Enabled: true},
		},
	}
	task := api.BackupTaskSpec{
		Name:        "daily",
		Enabled:     true,
		Schedule:    "0 1 * * *",
		StorageName: "s3-us-west",
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).Build()
	r := &ReconcilePerconaServerMongoDB{
		client: cl,
		scheme: scheme,
		crons:  stoppedCronRegistry(),
	}

	require.NoError(t, r.createOrUpdateBackupTaskAt(t.Context(), cr, task, now))

	list := api.PerconaServerMongoDBBackupList{}
	require.NoError(t, cl.List(t.Context(), &list, &client.ListOptions{Namespace: "db"}))
	assert.Empty(t, list.Items, "first install must not immediately create a backup")
}

func TestCatchUpMissedScheduledBackupRetriesCreateError(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 13, 1, 5, 0, 0, time.UTC)
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, api.SchemeBuilder.AddToScheme(scheme))

	cr := &api.PerconaServerMongoDB{
		Name: "cluster1", Namespace: "db",
		Spec: api.PerconaServerMongoDBSpec{
			CRVersion: "1.23.0",
			Backup:    api.BackupSpec{Enabled: true},
		},
	}
	task := api.BackupTaskSpec{
		Name:        "daily",
		Enabled:     true,
		Schedule:    "0 1 * * *",
		StorageName: "s3-us-west",
	}
	old := &api.PerconaServerMongoDBBackup{
		Name:              "cron-old",
		Namespace:         "db",
		CreationTimestamp: metav1.NewTime(time.Date(2026, 7, 12, 1, 0, 0, 0, time.UTC)),
		Labels:            naming.ScheduledBackupLabels(cr, &task),
		Spec: api.PerconaServerMongoDBBackupSpec{
			ClusterName: cr.Name,
			StorageName: task.StorageName,
		},
		Status: api.PerconaServerMongoDBBackupStatus{State: api.BackupStateReady},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr, old).Build()
	r := &ReconcilePerconaServerMongoDB{
		client: backupCreateErrorClient{Client: cl},
		scheme: scheme,
		crons:  stoppedCronRegistry(),
	}

	err := r.createOrUpdateBackupTaskAt(t.Context(), cr, task, now)
	require.ErrorContains(t, err, "create catch-up backup")
	_, stored := r.crons.backupJobs.Load(task.JobName(cr))
	assert.False(t, stored, "failed catch-up must not mark the schedule as registered")
	assert.Empty(t, r.crons.crons.Entries(), "failed catch-up must remove the cron entry")

	r.client = cl
	require.NoError(t, r.createOrUpdateBackupTaskAt(t.Context(), cr, task, now))

	list := api.PerconaServerMongoDBBackupList{}
	require.NoError(t, cl.List(t.Context(), &list, &client.ListOptions{Namespace: "db"}))
	assert.Len(t, list.Items, 2, "the next reconcile must retry the catch-up backup")
}
