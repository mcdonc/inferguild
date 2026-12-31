# Glossary

| Term           | Meaning                                     |
| -------------- | ------------------------------------------- |
| guild          | the member-side binary (#157): member verbs + `guild serve` |
| daemon         | the serving role a machine takes; `guild serve` runs the daemon |
| guildhall      | the control plane                           |
| groats         | credit units (mutual credit, spend-into-debt); from the fourpenny coin — "the big penny" that became the byword for a trifle |
| floor          | per-member credit limit, set by the assembly |
| common box     | the club's own account — opt-out surplus sweeps on the assembly's interval (daily by default), distributed floor-first |
| draw cap       | how much a member may draw from the common box per sweep interval, set by the assembly |
| foyer          | the club's front page |
| leaderboard    | the guild's one board — groats released, rolling 90 days, top ten places |
| Book of Rates  | the model catalog and price list            |
| sharpened      | a job flagged as delivering faster than its tier allows; the founder reviews it by hand |
| assembly       | a members' meeting / governance vote        |
| treasury       | where settled cash lands (deferred)         |
| canary         | fake secret routed to a node to test leaks  |
| personal node  | a member's own box hosting their own agent workspace |
| member token   | your credential as a member: approves your machines, opens your tab; never goes into an app |
| API key        | an app's credential, minted per app; it can spend your tab and nothing else |
| sponsor        | the member who writes your invitation                     |
| attestation    | an invitation's record: who drafted it, who signed, and why |
| cosign          | the second member's signature that makes an invite real    |
| node identity  | a machine's own credential, minted by `guild attach`       |
| state dir      | `~/.local/state/guild`: the daemon's identity, engine config, and pinned key |
| sweep          | the hall's periodic move of positive balances into the common box |
| slice          | the share of a surplus the sweep takes                    |
| keep-back      | the balance a member holds exempt from the sweep           |
| tier           | a model's performance class: a VRAM band and a speed band, with a price column |
| quant          | a model's quantization, the last part of its id (`-q4`)    |
| container      | the weight format an engine loads (gguf, safetensors, ...)  |
| rung           | a model's assurance level: what the club stands behind when it routes to it |
| hash-verified  | the rung where the daemon checked the weights byte by byte |
| challenge-verified | the rung where the engine passes the club's test questions now |
| founder        | the member who runs the hall and blesses the catalog; the first member |
| founding cohort | the members who can invite and vouch from day one    |
| tab            | your ledger record: balance, floor, and every entry   |
| proposal       | a model's draft entry, waiting for the founder's verdict |
| verdict        | the founder's approve or deny on a proposal           |
