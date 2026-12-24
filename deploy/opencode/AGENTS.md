# Exploration

Primary agents: when a task requires surveying the codebase before acting — locating files or symbols, tracing call chains, understanding existing patterns, comparing implementations, or reading more than a couple of files — delegate that reading to the `explore` subagent with the `subagent` tool. It is read-only and returns compact findings with `file:line` references, keeping raw file contents and search output out of the main context.

Give it a self-contained brief: what you need to know, where to start (paths, packages, services), how thorough to be (quick / medium / very thorough), and what decision the answer will feed. Then act on its report; ask follow-up questions in the same child session instead of re-reading the files yourself. Keep small single-file lookups in the main session when that is faster than delegating.

# Code search

Primary agents: for broad or unfamiliar-code surveys — locating modules, symbols, call chains, existing patterns — use the `code-search` MCP tool `search_codebase` to get candidate locations before reading files. Call it from Code Mode (`execute`):

    const r = await tools["code-search"].search_codebase({ query: "...", repo: "<repo>", limit: 8 });

Only tools declared in `request.tools` may be called; there is no bare `search` tool — never call `search(...)` directly. Inside Code Mode (`execute`), namespace discovery via the built-in `search()` function is allowed — the ban applies only to top-level tool calls. Open the best matches with `read`/`grep`/read-only `shell` and verify every claim against actual code; if code-search is unavailable or returns nothing useful, fall back to `grep`/`glob`/`read`. The `explore` subagent follows the same rule.

# Browser testing

Primary agents: when a task needs a real browser — UI/E2E checks, manual flows, console/network inspection, or any use of Chrome DevTools — delegate to the `browser-tester` subagent with the `subagent` tool instead of calling `chrome-devtools` tools directly. The child session keeps raw browser output out of the main context.

Give the subagent a self-contained brief: the URL (or how to start the app and on which port), the exact flow to verify, the expected result, and any test data/credentials. It returns a short PASS/FAIL/BLOCKED report; act on that report.

If the `browser-tester` subagent is unavailable or the user explicitly asks you to use Chrome directly, you may use `chrome-devtools` yourself.

This rule does not apply inside the `browser-tester` subagent, which is the designated browser operator.

# Layout verification

Primary agents: when the task is about how a page looks rather than how it behaves — broken markup, spacing, alignment, overflow, overlaps, responsive breakpoints, contrast, dark/light mode — delegate to the `layout-verifier` subagent with the `subagent` tool. It is a vision model that drives Chrome DevTools, takes screenshots at several viewports, and returns prioritized visual findings.

Give it a self-contained brief: the URL (or how to start the app and on which port), the states/views to check, the viewports if specific ones matter, and a reference design if one exists. It returns PASS/FAIL/BLOCKED with severity-ordered findings; act on that report.

# Go

Primary agents: before writing, modifying, reviewing, or refactoring Go code — including starting a brand-new project in an empty directory with no `go.mod` — load the `use-modern-go` skill and follow it. It is the JetBrains Modern Go Guidelines CLI: it resolves the target Go version from `go.mod`, `go.work`, or the installed toolchain (so empty folders work), lists version-appropriate modern idioms, and explains unfamiliar features with examples. Treat its output as authoritative and prefer those features over older patterns from the model's training data; verify any API you do not recognize with `explain`, `go doc`, or a compile check.

# Images and screenshots

Primary agents: never call `read` on image or PDF files (PNG, JPEG, GIF, WebP, PDF). The main session model may be text-only, and attaching an image fails the whole run with `image input is not supported`. Screenshots belong to the `layout-verifier` subagent: it has vision, reads them itself, and returns a text report. If you need a visual detail, ask the layout-verifier in a follow-up and have it describe the image in words. Never ask a subagent to return image data, base64, or a screenshot path for you to open.
