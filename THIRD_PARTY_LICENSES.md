# Third-Party Licenses

`agy-remote` embeds offline frontend libraries (in `internal/client/ui/vendor/`) and links Go modules so the client ships as a single self-contained binary with zero CDN dependencies.

## Embedded Frontend Assets (`internal/client/ui/vendor/`)

| Package | Version | License | Source |
| :--- | :--- | :--- | :--- |
| marked | 18.4.2 | MIT | https://github.com/markedjs/marked |
| DOMPurify | 3.5.1 | Apache-2.0 / MPL-2.0 | https://github.com/cure53/DOMPurify |
| highlight.js (+ `github-dark` CSS) | 11.13.0 | BSD-3-Clause | https://github.com/highlightjs/highlight.js |
| KaTeX (+ `.woff2` fonts) | 0.16.x | MIT | https://github.com/KaTeX/KaTeX |
| Mermaid | 11.x | MIT | https://github.com/mermaid-js/mermaid |

## Go Dependencies (`go.mod`)

| Module | Version | License | Source |
| :--- | :--- | :--- | :--- |
| `github.com/gorilla/websocket` | v1.5.3 | BSD-2-Clause | https://github.com/gorilla/websocket |
| `golang.org/x/crypto` | v0.62.0 | BSD-3-Clause | https://cs.opensource.google/go/x/crypto |
| `golang.org/x/term` | v0.49.0 | BSD-3-Clause | https://cs.opensource.google/go/x/term |
| `golang.org/x/sys` | v0.51.0 | BSD-3-Clause | https://cs.opensource.google/go/x/sys |
