package native

import (
	config "github.com/hmlax/muskdeer/deer/pb/common/config/v1"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
)

// WashSourceQueueCapacity absorbs short source bursts without an unbounded
// backlog. It bounds pending observations, never instance count or send rate.
const WashSourceQueueCapacity = 64

// WashSourceConcurrency bounds outstanding current source publications per
// instance. Shared RPC admission remains the process-wide downstream bound.
const WashSourceConcurrency = 4

// WashSourceReplayWindow retains at least the local queue and in-flight cohort.
// Retired source identities remain fenced by a monotonically increasing floor.
const WashSourceReplayWindow = WashSourceQueueCapacity + WashSourceConcurrency

// WashFollowsSource selects the explicit zero-interval development trade mode.
func WashFollowsSource(policy *common.VenuePolicy) bool {
	tape := policy.GetSyntheticTape()
	return tape != nil && tape.DevelopmentOnly && tape.Mode == config.SyntheticTapeMode_SYNTHETIC_TAPE_MODE_AGG_TRADE &&
		tape.Interval != nil && tape.Interval.AsDuration() == 0
}
