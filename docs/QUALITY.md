# Quality infrastructure

These commands add measurements and analysis without changing the runtime.
Run them from the repository root. Python invocations use isolated mode.

| Command | Result |
| --- | --- |
| make quality-bench | Five samples per benchmark; compare medians against tools/bench-baseline.json |
| make quality-coverage | Full Go tests with atomic coverage; profile, function summary, HTML, JSON total |
| make quality-static | Pinned staticcheck with staticcheck.conf; fail on findings beyond the reviewed baseline |
| make quality-lint | Pinned golangci-lint v2 with .golangci.yml; monotonic ratchet baseline (only tightens, fails on any new finding) |
| make quality-vuln | Pinned govulncheck against the current public vulnerability DB; nonzero on reachable vulnerabilities or tool errors |

The Make targets select the exact Go version in go.mod. Each prints a retained
temporary report directory. For a predictable location, use for example
python3 -I -B tools/quality.py coverage --out /tmp/my-new-coverage-directory.
The directory must not exist. No command deletes an existing report or
overwrites a baseline. Tests use isolated HOME and RECALLDOCK_DATA_DIR.

## Performance

The suite covers query normalization, term extraction, ASCII/CJK/single-CJK
preview search over 128 synthetic observations, and compressed sync reads.
Setup and warmup are excluded. Searches verify eight expected results and do
not record recalls. Gzip reads verify their payload on every iteration.

The gate compares medians of five 200ms samples, one Go CPU, GOMAXPROCS=2.
Allowed increases are 50% ns/op, 20% B/op, and 10% allocs/op. Missing samples,
invalid values, differing Go version/OS/architecture/CPU model/parameters,
tool failures, and threshold regressions fail. A zero baseline permits no
increase. Timing thresholds allow runner noise; this is a coarse regression
alarm, not a statistical significance test or a throughput SLA.

The checked-in baseline was measured on Linux amd64 with Go 1.25.10 and an
Intel i5-1155G7. It is a reproducible reference for that environment, not a
portable timing target. CI runs tools/bench-ci.sh: it checks out the PR base
(or previous push commit), copies only the synthetic benchmark tests into
that temporary checkout, measures base and current code on the same runner,
and compares them. A tag with no push-before commit uses HEAD^.

To propose a new local baseline, run
GOTOOLCHAIN=go1.25.10 python3 -I -B tools/quality.py bench --record /tmp/new-bench-baseline.json.
Review the raw benchmark report and environment before replacing the tracked
file. CI never rewrites the tracked baseline. Benchmark API compatibility
with a chosen older base is required; incompatible suites fail visibly.

## Static analysis and vulnerabilities

staticcheck v0.8.2 supports the repository's Go 1.26 toolchain. The config
inherits upstream checks and adds ST1005. Remaining reviewed findings are listed
individually in tools/staticcheck-baseline.json as technical debt. Matching
uses file, diagnostic code, message and occurrence count; line-number-only
movement does not create false positives. New findings fail; removed findings
do not fail. To refresh, record a NEW file with the staticcheck --record
option and review the changes. Do not add broad suppression rules.

golangci-lint v2.16.0 runs `.golangci.yml` (`bodyclose`, `errcheck`, `errorlint`,
`govet`, `ineffassign`, `misspell`, `rowserrcheck`, `sqlclosecheck`, `staticcheck`,
`unconvert`, `unused`) against `tools/golangci-baseline.json` as a strict
monotonic ratchet:
- Any finding absent from the baseline (or appearing more times than recorded)
  fails the gate (`exit 1`).
- Use `python3 -I -B tools/quality.py golangci --tighten /tmp/new-golangci-baseline.json`
  to shrink the baseline after fixing debt. `--tighten` computes the multiset
  intersection of current and baseline findings and refuses to run if any new
  finding exists, guaranteeing the ratchet only tightens and never loosens.

govulncheck v1.1.4 uses source mode on ./..., reports reachable vulnerabilities
as well as other affected modules/packages, and retains its full text output.
Network/compile failures also fail. No vulnerability allowlist is used.
Upgrading to Go 1.26.12 and mcp-go v1.10.0 cleared the prior 21 reachable
vulnerabilities; CI keeps this step advisory because the public vulnerability
database changes independently of source, while the local command and Make
target retain a failing exit status.

CI uploads reports using actions/upload-artifact even after a failed step.
gate-fast includes the quality-script regression tests; the four heavyweight
checks have explicit targets and do not change gate-fast/gate-full semantics.
No release, install, tag, or push is performed by these commands.
