package mongo

import (
	"context"
	"time"
)

func (m *ConfigMembers) SetVotes(compareWith ConfigMembers, unsafePSA bool, primary string) {
	m.setVotes(compareWith, unsafePSA, primary)
}

func (m *ConfigMembers) LimitVotingChanges(ctx context.Context, prev ConfigMembers, primary string) bool {
	return m.limitVotingChanges(ctx, prev, primary)
}

func ElectableSecondaryLag(cfg RSConfig, status Status) (string, time.Duration, error) {
	return electableSecondaryLag(cfg, status)
}

func ElectableOptimes(cfg RSConfig, status Status) map[string]time.Time {
	return electableOptimes(cfg, status)
}

func SecondaryProgressed(prev, cur map[string]time.Time) bool {
	return secondaryProgressed(prev, cur)
}

func WaitSecondaryCatchUp(
	ctx context.Context,
	state func(context.Context) (RSConfig, Status, error),
	pollInterval, maxLag, stallTimeout, timeout time.Duration,
) error {
	return waitSecondaryCatchUp(ctx, state, pollInterval, maxLag, stallTimeout, timeout)
}
