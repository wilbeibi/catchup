# Fixed before the held-out run, 24 December 2026

- Policy: Haiku 5.5 does the job; one Haiku 5.5 review at high effort; up to three repairs by Haiku 5.5; then Opus 5.6 from clean code.
- Held-out set: every job dated 1 August 2026 or later (69). Two others were seen while building and are left out. Commits over 700 source lines are left out.
- Wrong work passed = jobs where the check passed and a landed test failed, over all held-out jobs. Goal: under 2%.
- Finished = every landed test passes on the delivered change. Goal: within 2 points of Opus 5.6 alone.
- Cost = list prices reported by Claude Code, everything the run paid for. Goal: 80% below Opus 5.6 alone.
- No job is dropped after the run starts. If a landed test turns out to ask for something nobody could know, both scores are given.
