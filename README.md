# gtrain

gtrain is a local merge train for Git repositories. It puts independent changes
in separate worktrees, tests them together in a chosen order and checks
review and CI evidence before delivery. Use it when several branches pass
their own tests but may break one another on the target branch.

A **unit** is one change. A **train** is a local branch assembled from units.
A unit review (L1) checks a single change. A coupling review (L2) checks how
the changes interact. The ledger records what was tested, reviewed and
merged so another invocation can resume the work.

## Build and install from a checkout

Use Go 1.27.2, Make and Git on Linux or macOS. The test suite also uses a
C compiler for the race detector, Bash and zsh. Some worker templates
require zsh at `/bin/zsh`. Run commands only in trusted repositories.
Policies can run shell commands and configured review tools can read code.

```sh
make build
./bin/gtrain --help
export PATH="$PWD/bin:$PATH"
```

This puts the locally built binary on PATH for the current shell. No service
is started. To run the full formatting, vet and race checks, use `make test`.
GitHub Actions runs `make test` and `make build` for pull requests, pushes to `main` and merge groups.
The Go module path is `github.com/nexu-io/gtrain`.

## First local check

With `gtrain` on PATH and a Git identity configured, try this in a new
directory. It needs no remote, review service or forge account.

```sh
git init -b main demo
cd demo
mkdir .train
cat > .train/policy <<'YAML'
version: 1
checks:
  unit:
    - name: greeting
      run: grep -qx hello greeting.txt
  train:
    - name: combined
      run: grep -qx hello greeting.txt
YAML
git add .train/policy
git commit -m "Define the greeting check"
echo hello > greeting.txt
gtrain policy check --file greeting.txt
gtrain try --base HEAD
```

Change the greeting and rerun the last command to see the failing check.
`try` uses the working tree. Its draft receipts cannot satisfy delivery
gates. Use `check` on committed changes for gate evidence.

## Assemble a batch

For delivery, use a checkout with a remote-tracking target such as
`origin/main`, a committed `.train/policy` and an authenticated forge CLI
(`gh` for GitHub or `tea` for Forgejo). Review commands need a configured
reviewer. Copy [the model configuration](config/models.yaml) to a location
of your choice, select available runners and model IDs, and set
`GTRAIN_MODELS` to its absolute path. Alternatively use a custom review
command with `--cmd`. See `gtrain review --help` and `gtrain coupling --help`.

```sh
gtrain start batch
gtrain spawn alpha --spec "Add the first change" --from origin/main
gtrain spawn beta --spec "Add the second change" --from origin/main
# Edit and commit in each printed worktree, then return to the main checkout.
gtrain check alpha --no-review
gtrain review alpha
gtrain check beta --no-review
gtrain review beta
gtrain board alpha beta --keep-worktree
gtrain check --train batch
gtrain coupling --train batch
gtrain status
```

Use `gtrain verdict train:train/batch --gate dispatch` to inspect missing
evidence. Once checks and review pass, use `gtrain dispatch --train batch`.
The default opens a draft. After remote checks and required reviews pass,
use `gtrain pr --train batch --ready --merge` for combined delivery.
For individual PRs, open them before boarding and follow the next section.
The [Herbarium policy](examples/herbarium/policy.yaml) illustrates a
multi-module project with parallel checks, path filters and upstream sync.
Its example scripts, login and remote are placeholders.

## Delivery modes

By default, `dispatch` publishes one train PR. Leave `forge.merge` at
`rebase` or set it to `merge`. Squashing a combined train is rejected.

The dispatch limit (`forge.max_open_prs`, default 2) counts open PRs on
registered train branches, including the PR about to be created. A recorded
number must agree with the branch. The ledger normally lives under the Git
common directory in `train/`. Worktrees share it, independent clones and
machines do not. An unregistered train from another machine looks like an
unrelated PR. Use a single dispatch clone for a repository-wide limit.
Unknown counts block dispatch, including incomplete pages, conflicting
identities or missing fork information. GitHub and managed repositories require an
authenticated `gh` with read access for the paginated GraphQL listing.
The helper's list can silently truncate and does not identify forks.
We check unique numbers against the total before using same-repository
heads for the limit and for dispatch recovery. Writes still use the
configured adapter.

### One squash per source PR

Commit this setting on the target branch and use it in the main checkout.

```yaml
version: 1
forge:
  kind: github
  per_pr_squash: true
```

Use Git with `merge-tree --write-tree` and an authenticated GitHub CLI.
Each unit needs its own existing open PR from its source branch to the
train's target. Push those branches and open the PRs before boarding.
Keep source branches available for changes with `board --keep-worktree`.
Run the normal unit checks and reviews, then, for example,

```sh
gtrain board alpha beta --keep-worktree
gtrain check --train batch
gtrain coupling --train batch
gtrain dispatch --train batch
gtrain pr --train batch --merge
gtrain status
```

Dispatch seals a local plan in boarding order. It neither pushes the train
nor creates a PR. Each PR keeps its own authorship, discussion and reviews.
The combined train must pass checks and coupling. Each source head must pass
the merge gate, including reported CI, review and sensitive-path approval
requirements. Draft PRs must be made ready separately. There is no override
or administrative merge in this mode. Run delivery manually, not via patrol.

A failed or pending PR stops the batch. Fix the check or obtain review and
rerun `pr --merge`. The ledger records verified merges and the next number.
After interruption the command also reconciles a merge already on GitHub.
A changed head, retarget, unrelated base move or tree mismatch invalidates
the plan. Inspect any changes already on the target, start a fresh train on
the updated base with only the remaining PRs, and repeat checks, reviews and
dispatch. Do not reuse the stale plan. The last merge automatically runs
`land`. If cleanup was interrupted, rerun `land --train batch`. Every
reported merge commit must be on the fetched target with the expected
single parent and tested tree. Neither `--merged` nor `--force` bypasses this.

Squash-only and linear histories use GitHub's squash endpoint with a pinned
head. A merge queue must use squash with a maximum of one entry per merge.
The queue must be verifiably empty before enqueue. The request pins the
head. At enqueue and on each `pr --merge` poll, the PR must be first
and the target tip must still match the tested parent. While GitHub is
forming a merge group, only `QUEUED` may lack a base commit. Keep waiting
and recheck on the next poll. Any reported base must match the parent.
`AWAITING_CHECKS`, `MERGEABLE` and `LOCKED` also mean wait, never merged.
On `UNMERGEABLE`, an unknown state, a lost position or an invalid base,
we attempt to dequeue and stop. If the head or target branch changed,
we stop without removing a potentially unrelated entry. Inspect GitHub
immediately if enqueue or dequeue cannot be confirmed. The empty-queue
query and enqueue are separate operations. GitHub may reorder or merge
entries before cancellation or between polls. There is no background
monitor. A queued PR pauses the command with a nonzero
exit. Rerun after processing. Eviction blocks progress until investigated
and manually requeued. A queue-generated commit is accepted only after the
same parent, tree and ancestry checks. The client previews each merge and
checks the live target immediately before requesting it. GitHub cannot
atomically pin the target ref or tree with the head. A concurrent target
change (including a different queue entry) may therefore be detected only
after GitHub has written a commit. The train stops without undoing it.
Serialize target updates during delivery. For pre-merge enforcement use
required checks on the server. Stacked trains, upstream sync, unrepresented
train-only changes, ambiguous PRs, Forgejo and managed forges are unsupported here.

## Optional integrations and limits

- No background service is required. The example patrol list is empty.
  The patrol script can merge eligible combined PRs when explicitly configured.
- The optional `sinks.notifier.bind` map associates a unit or train with a
  `board/item` reference. Supply a `gtrain-notify` executable on PATH that
  accepts `comment REF TEXT --notify-only --as LABEL` and `show REF --json`.
  The latter must return existing comment text so retries can detect event IDs.
  Identity precedence is `--as`, `TRAIN_AS`, then `GTRAIN_NOTIFY_AS`.
- The optional `managed` forge adapter expects an external `forge-helper`
  with `repo list --enabled` and `gh pr` subcommands. It cannot merge PRs.
  Neither helper ships with gtrain. Ordinary GitHub and Forgejo delivery
  does not require them.
- By default, `--repo NAME` looks under `$HOME/code` and worktrees live
  under `$HOME/code/.worktree/<repository>`.
  Keep unrelated clones with the same name isolated. Event history and
  check receipts stay local unless you configure an event sink.

## License

[Apache License 2.0](LICENSE)
