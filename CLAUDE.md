# gcost

Go, standard library only, one binary (`main.go`), needs `gcloud` only to run commands and read bucket settings.

- `data/prices.json`: Cloud Storage SKUs from the Cloud Billing Catalog API (free to call), made by `go run ./tools/fetchprices`. Never edit by hand. Embedded with go:embed (`data/embed.go`).
- `data/rates.json` (`internal/rates`): prices beyond Cloud Storage requests (BigQuery so far), each with its source and date; `go run ./tools/fetchprices -rates` rebuilds it. Never invent a price: a missing one makes the command ask.
- `internal/realbin/allow.go`: the only cloud commands gcost itself may run (free describes, the access token, `bq query --dry_run`). Add to it only a call that's free and changes nothing, with the proof in its comment.
- `data/ops.yaml`: how commands become billed operations, in JSON syntax (valid YAML, no parser needed). Every rule cites a URL and a checked date; change the date only after re-reading the page.
- `internal/parse` (command line), `internal/facts` (lookups and their fallbacks), `internal/pricing` (SKU lookups), `internal/estimate` (the bill), `internal/mcp`, `internal/hook`, `internal/app` (wiring).
- gcost must never list a bucket, read or write an object, or block a person because a lookup failed. Every gap becomes an assumption, a lower confidence, a wider range or a warning.
- Unit tests (`go test ./...`) use fixtures and fakes only: no network, no gcloud. End-to-end tests (`e2e/`, build tag `e2e`) spend real money: run them only with the owner's approval (docs/testing.md).
- Never run a gcloud command against a real bucket while developing; use `--offline` and the fakes.

<!-- lab-rules:start -->
## Useful AI Lab rules

This repository is part of the Useful AI Lab (usefulailab.org). The full rules are docs/lab-rules.md in github.com/dcreey/useful-ai-lab; read them before changing this repo. The ones never to break:

- No running cost: no paid servers, no paid or metered APIs (AI included).
- No tracking, ads or third-party scripts.
- No secrets in the repo, ever.
- Pin everything: actions by commit SHA, dependencies in a lock file, tools by version.
- Nothing personal in a URL or link.
- Show unknown as unknown (rule 37); keep code, comments and text concise (rule 39).
- Commit freely; push to main only when the owner says so (main is live).
<!-- lab-rules:end -->
