// Command guildhall's challenge wiring (#90): the boot path for
// the probe file and the scheduler, the seams that hand the
// scheduler to the hub and the relay, and the loop's start and
// stop. The helpers keep the nil shapes honest the same way
// catalogOf does: a guildhall without --challenges wires no
// callback and no mint, and every consumer keeps its pre-#90
// behavior.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/challenge"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// openChallenges loads the probe file (#90) when the flag names one,
// and returns nil,nil when it names nothing — a guildhall without a
// probe file runs no scheduler, and the challenge rung stays
// unminted. That is the valid shape for a dev deployment. The guild
// key is loaded here: the same key that signs the catalog signs
// every set. The caller prints and exits, like its other boot
// failures.
func openChallenges(cfg serverCfg, log *slog.Logger) (*challenge.Store, error) {
	if cfg.challengesPath == "" {
		return nil, nil
	}
	key, err := catalog.LoadPrivateKey(cfg.catalogKeyPath)
	if err != nil {
		return nil, err
	}
	st, err := challenge.Open(
		challenge.StoreConfig{Path: cfg.challengesPath, Key: key, Log: log},
	)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(
		os.Stderr,
		"guildhall: challenges open: %s (%d models; spot checks every %s, sets "+
			"rotate every %s)\n",
		cfg.challengesPath,
		st.Size(),
		cfg.challengeInterval,
		cfg.challengeRotate,
	)
	return st, nil
}

// challengeSchedulerOf builds the scheduler (#90) over an opened
// store and the catalog's behavioral seam (#92), nil when there is
// no store — a guildhall without a probe file wires no callback and
// no mint, and the relay keeps the pre-#90 shape. A catalog without
// answer keys judges structure alone: Profiles reads the private
// view, and every reference the founder records sharpens the
// verdict without a restart.
func challengeSchedulerOf(
	st *challenge.Store,
	profiles challenge.Profiles,
	cfg serverCfg,
	log *slog.Logger,
) *challenge.Scheduler {
	if st == nil {
		return nil
	}
	return challenge.New(challenge.SchedulerConfig{
		Store: st, Profiles: profiles,
		Interval: cfg.challengeInterval, RotateEvery: cfg.challengeRotate,
		Log: log,
	})
}

// challengeProfilesOf wraps a *catalog.Service as the scheduler's
// Profiles seam (#92) without the nil-interface trap (catalogOf's
// shape): no catalog, no answer key — every probe judges
// structurally alone.
func challengeProfilesOf(cat *catalog.Service) challenge.Profiles {
	if cat == nil {
		return nil
	}
	return cat
}

// challengeCallbackOf wraps a *challenge.Scheduler as the hub's
// OnChallenge callback without the nil-interface trap (catalogOf's
// shape): nil scheduler, nil callback — the hub touches and drops
// the frames.
func challengeCallbackOf(
	s *challenge.Scheduler,
) func(string, *protocol.ChallengeResult) {
	if s == nil {
		return nil
	}
	return s.OnResult
}

// challengeVerdictsOf wraps a *challenge.Scheduler as the relay's
// Verdicts seam (#90), nil when there is no scheduler — no minter,
// every slot routes on its advertised rung alone.
func challengeVerdictsOf(s *challenge.Scheduler) relay.Verdicts {
	if s == nil {
		return nil
	}
	return s
}

// startChallenges runs the scheduler loop (#90) until shutdown
// cancels it: rotate on cadence, dispatch what is due, judge what
// comes back. The hub callback carries the results in.
func startChallenges(s *challenge.Scheduler) context.CancelFunc {
	ctx, cancel := context.WithCancel(context.Background())
	if s != nil {
		go s.Run(ctx)
	}
	return cancel
}

// openCuratedStores opens the two founder-curated files the boot
// needs — the catalog (#42) and the challenge probe store (#90) —
// both validated and signed before anything trusts them. The file
// watches start later, after the listener is up.
func openCuratedStores(
	cfg serverCfg,
	log *slog.Logger,
) (*catalog.Service, *challenge.Store, error) {
	cat, err := openCatalog(cfg, log)
	if err != nil {
		return nil, nil, err
	}
	chal, err := openChallenges(cfg, log)
	if err != nil {
		return nil, nil, err
	}
	return cat, chal, nil
}
