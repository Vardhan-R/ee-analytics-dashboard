# Test data

Everything here is **synthetic**. No file contains a response, name, identifier or finding from a real system.

| File | Used by | What it is |
|---|---|---|
| `security-feed.example.json` | `internal/app` (`TestSonarAndSecurityFeedSources`), `docs/operations.md` | Example of the approved lifecycle-findings export format read by `security.feeds` |
| `veracode-results.example.json` | `internal/veracode` documentation example | Shape of a Veracode Pipeline Scan `results.json` reduced to the fields the parser reads |

Most fixtures are built in code, because they need exact, explained numbers:

- `internal/fixture` — synthetic organisation, repositories, pull requests, bugs, QA cases, analyses, findings and
  scans written through the normal storage functions (`fixture.World`), plus the labelled demo data set (`fixture.Demo`).
- `internal/app/mocks_test.go` — mock Microsoft Graph, Azure DevOps and JIRA Cloud services and a real local Git repository.
- `internal/metrics/scenario_test.go` — the reference scenario with every expected number spelled out.
- Client packages (`internal/ado`, `internal/jira`, `internal/graph`, `internal/gitx`) carry their own mock servers and repositories.
