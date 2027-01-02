package memberapi

// Reliability is the side column's wire shape (#270, #267): the
// member's reliability over the commitment window. UptimeBP is
// uptime while advertised in basis points — offered time over
// advertised time, times ten thousand — and null when the member's
// nodes never advertised in the window: there is no denominator,
// and a zero would read as a measure, not an absence. Completed
// and Interrupted are the job counts the interruption rate reads
// on: Interrupted over the two summed is the share of the member's
// finished work the nodes' own session ends cut.
type Reliability struct {
	UptimeBP    *int  `json:"uptime_bp"`
	Completed   int64 `json:"completed"`
	Interrupted int64 `json:"interrupted"`
}

// LeaderboardRow is the board row's wire shape: the member, the
// groats they released over the window, and the reliability side
// column (#270) — null when the member's nodes never advertised in
// the commitment window.
type LeaderboardRow struct {
	Member      string       `json:"member"`
	Released    int64        `json:"released"`
	Reliability *Reliability `json:"reliability"`
}

// Leaderboard is GET /leaderboard's whole answer (#267, #285): the
// window the board rolls over, the ranked rows, the count the cut
// leaves out, and the reliability window the side column reads.
// The JSON board is byte-for-byte the same shape the browser half
// renders and the CLI's `guild leaderboard` decodes.
type Leaderboard struct {
	WindowDays            int              `json:"window_days"`
	ReliabilityWindowDays int              `json:"reliability_window_days"`
	Ranked                []LeaderboardRow `json:"ranked"`
	NotShown              int              `json:"not_shown"`
}
