package main

// The daemon's boot gates (moved out of cli.go with issue #290's
// cobra migration): the credential stores the auth mode needs, and
// the flag-combination refusals no flag combination can mean. The
// tree lives in cli.go; the daemon's body in main.go.

import (
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/protocol"
)

func openAuthStores(
	log *slog.Logger, cfg serverCfg, led *ledger.Store,
) (
	membertoken.Store, apikey.Store, int,
) {
	if !cfg.auth {
		return nil, nil, 0
	}
	if led == nil {
		log.Error("auth on needs the ledger — --ledger names no store")
		return nil, nil, 1
	}
	if n, err := credstore.ImportMemberTokensFile(
		led, cfg.memberTokensPath,
	); err != nil {
		log.Error("the member-token seed import failed", "err", err)
		return nil, nil, 1
	} else if n > 0 {
		log.Info("seeded member-token hashes from the file into the "+
			"ledger", "count", n)
	}
	if n, err := credstore.ImportAPIKeysFile(led, cfg.apiKeysPath); err != nil {
		log.Error("the API-key seed import failed", "err", err)
		return nil, nil, 1
	} else if n > 0 {
		log.Info("seeded API-key hashes from the file into the ledger",
			"count", n)
	}
	return credstore.NewMemberTokens(led), credstore.NewAPIKeys(led), 0
}

func validateBootFlags(
	nodeTokensPath string,
	ledgerPath string,
	auth bool,
	memberTokensPath, apiKeysPath string,
	catalogPath, catalogKeyPath, releaseDir string,
	tlsCert, tlsKeyPath string,
	floor, rate, maxTokens int64,
	maxTokS float64,
	backupDir string,
	backupInterval time.Duration,
	backupKeep int,
	assuranceFloor string,
	challengesPath string,
	challengeInterval, challengeRotate time.Duration,
) error {
	if err := validateBillingFlags(floor, rate, maxTokens, maxTokS); err != nil {
		return err
	}
	if protocol.AssuranceRank(assuranceFloor) < 0 {
		return fmt.Errorf(
			"--assurance-floor is %q — one of declared, challenge-verified, "+
				"hash-verified (the rungs §3's models[].assurance carries)",
			assuranceFloor,
		)
	}
	if ledgerPath == "" {
		return fmt.Errorf(
			"--ledger is required: the credential stores live in the ledger " +
				"(#232) — the node-token, member-token, and API-key flags seed it",
		)
	}
	if catalogPath != "" && catalogKeyPath == "" {
		return fmt.Errorf(
			"--catalog needs --catalog-key (the founder curates the file, the key " +
				"signs it)",
		)
	}
	if (tlsCert == "") != (tlsKeyPath == "") {
		return fmt.Errorf(
			"--tls-cert and --tls-key name the pair (the chain the listener serves, " +
				"the key that unlocks it) — give both or neither",
		)
	}
	if err := validateChallengeFlags(
		challengesPath,
		catalogKeyPath,
		challengeInterval,
		challengeRotate,
	); err != nil {
		return err
	}
	if err := validateBackupFlags(
		backupDir,
		backupInterval,
		backupKeep,
	); err != nil {
		return err
	}
	return nil
}

func validateChallengeFlags(
	challengesPath, catalogKeyPath string,
	challengeInterval, challengeRotate time.Duration,
) error {
	if challengesPath == "" {
		return nil
	}
	if catalogKeyPath == "" {
		return fmt.Errorf(
			"--challenges needs --catalog-key — the same guild key that signs the " +
				"catalog signs every challenge set (#90)",
		)
	}
	if challengeInterval <= 0 {
		return fmt.Errorf(
			"--challenge-interval is %s; a spot-check cadence must be positive",
			challengeInterval,
		)
	}
	if challengeRotate <= 0 {
		return fmt.Errorf(
			"--challenge-rotate is %s; a rotation cadence must be positive",
			challengeRotate,
		)
	}
	return nil
}

func validateBackupFlags(
	backupDir string,
	backupInterval time.Duration,
	backupKeep int,
) error {
	if backupDir == "" {
		return nil
	}
	if backupInterval <= 0 {
		return fmt.Errorf(
			"--backup-interval is %s; a snapshot cadence must be positive",
			backupInterval,
		)
	}
	if backupInterval < time.Minute {
		return fmt.Errorf(
			"--backup-interval is %s; the floor is one minute — anything smaller is "+
				"a snapshot storm",
			backupInterval,
		)
	}
	if backupKeep < 1 {
		return fmt.Errorf(
			"--backup-keep is %d; retention never deletes the only copy, so at least "+
				"one snapshot is kept",
			backupKeep,
		)
	}
	return nil
}

func validateBillingFlags(floor, rate, maxTokens int64, maxTokS float64) error {
	if floor > 0 {
		return fmt.Errorf(
			"--floor is how negative a balance may go (−100, not 100) — it must be ≤ 0",
		)
	}
	if rate < 0 {
		return fmt.Errorf(
			"--rate cannot be negative — a negative rate would pay members to spend",
		)
	}
	if maxTokens <= 0 {
		return fmt.Errorf(
			"--max-tokens is the worst-case budget a request that omits one is " +
				"priced at — it must be positive",
		)
	}
	if math.IsNaN(maxTokS) || math.IsInf(maxTokS, 0) || maxTokS < 0 {
		return fmt.Errorf(
			"--max-tok-s is the plausibility ceiling in tokens per second — it must " +
				"be zero (unjudged) or a positive finite number",
		)
	}
	return nil
}
