# downshift

Do coding jobs with the cheapest model, check the work strictly, and pay for the top model only when the check fails.

    downshift run "claude: drop local commands such as /model from the timeline"

It works on a clean copy of your repository, leaves one finished change uncommitted in your tree, and keeps a receipt: models tried, cost, and what the check said. One job in ten goes straight to the top model, so `downshift report` can compare the two on your real work after 14 days.

Works on Go, Rust and Python repositories with tests. Needs the `claude` command, signed in.

## Does it work in your code?

Do not take it on trust. downshift can replay your own past commits, with the tests that landed with them hidden, and score itself:

    downshift mine ~/src/yourrepo          # find commits whose tests can judge them
    downshift split -cut 2026-08-01        # older jobs for tuning, newer ones held out
    downshift word -model opus             # write each job's request, then audit it for fairness
    downshift trial -jobs held             # cheap first, checked, exactly as `run` does it
    downshift solve -jobs held -model opus # the top model alone, to compare
    downshift score -jobs held

Replaying needs Linux and root, because the worker is shut away from the answers: it sees only the old code at `/job`, with no git history, no network, and nothing of the job store.

Everything is stored in `~/.downshift`, readable only by you. Every paid step is stored once, so an interrupted replay continues without paying twice.
