[RagCode](../../../README.md) › plans

# Problem reports written with the user's AI agent

Status: a proposal for a later 2.x version. Nothing on this page is built yet.

## Why

Every framework has idioms our parsers do not know yet, and only the people who
use RagCode on their own code can tell us which gaps matter. A good report
takes work, though, and the agent that saw the wrong answer already has most of
what goes in it.

The program itself must not send anything. A report made from somebody's project
can carry private code. So the agent writes the report, the user reads all of it,
and it is sent only if the user says yes.

## Rules

1. Nothing is sent without consent. The user sees the exact text first. No answer
   means no report.
2. No code from the project. The report shows the pattern in a small example with
   invented names. It has no paths, project names or identifiers.
3. The server does not collect, store or send reports. The user's agent does the
   work, following text we ship in `RAGCODE.md`.
4. The issue is opened from the user's own GitHub account.

## Reporting a wrong answer

```mermaid
flowchart TD
    A[An answer looks wrong or incomplete] --> B{Confirmed against<br/>the source code?}
    B -->|no| Z[No report]
    B -->|yes| C{Latest RagCode?<br/>rag_server_info}
    C -->|no| U[Ask the user to update<br/>and check again]
    C -->|yes| K{Known limitation, or already<br/>reported for this project?}
    K -->|yes| Z
    K -->|no| D[Write the report]
    D --> S{Same pattern in<br/>an open issue?}
    S -->|yes| R[Offer a comment there]
    S -->|no| N[Offer a new issue]
    R --> Q{User reads it<br/>and says yes?}
    N --> Q
    Q -->|no| Z
    Q -->|yes| G{gh installed<br/>and signed in?}
    G -->|yes| I[gh issue create]
    G -->|no| L[Link to a filled-in form,<br/>the user submits it]
    I --> M[Give the user the link]
    L --> M
```

The report holds the RagCode version, the language, the tool, its input, the
answer, the expected answer and the example. The user can edit it before it is
sent.

The agent records what it reported in `<project>/.ragcode/reports.json`, so it
does not offer the same thing twice. It offers at most one report per
conversation.

The limits we already know are in the "Known limitations" section of each package
README. For this feature they need one page the agent can check,
`KNOWN-LIMITATIONS.md`.

## Reporting that RagCode does not run well

When the server does not start, indexing stalls or edits are not noticed, we need
facts about the machine. The server may be the broken part, so a command has to
collect them: `rag-code-mcp -diagnose`. It prints a summary and exits. It reads
only RagCode's own files, writes nothing and opens no connection.

| Part | What is printed |
|---|---|
| RagCode | version, stdio or HTTP, how many other servers run and for how long |
| System | operating system and version, architecture, processors, memory, WSL 1 or 2 |
| Embedding model | runtime version and variant (`cpu`, `vulkan`), model, whether both files are on disk, the error class of the last start |
| Configuration | the keys that differ from the defaults; a path is shown as `<path>` and a URL as `<url>` |
| Each project | a number instead of its name, the file system type, watched or not, files per language, duration and result of the last run |
| Log | the last 50 warnings and errors, with paths replaced, and how often each one occurs |

Only what is in this table is printed. Paths, file names, symbol names, searches,
file content, user and host names, environment variables and credentials are not.
A test fills a home directory, projects and a log with marker strings and fails if
one of them reaches the output.

The user reads the summary, may delete lines, and sends it the same way as above.
If the summary already explains the problem (too little memory, a download that
failed, an old version), the agent tells the user what to do instead of opening an
issue.

## Keeping the issue list usable

Agents write issues faster than we can read them. Besides the rules above:

- Issue forms with required fields, one for wrong answers and one for runtime
  problems. A GitHub Action closes an issue from an agent when a field is missing
  or the title matches an open one, and says why.
- The labels `from-agent` and `runtime`, so these issues can be handled together.
- If a flood comes anyway, GitHub can limit issues to earlier contributors for a
  while.

We cannot force somebody else's agent to follow these rules. That is why consent
comes first and why the issue belongs to the user, who can close it.

## What has to be built

| Where | What |
|---|---|
| `engine/iderules.go` | a section in `RAGCODE.md` with the steps above |
| `cmd/rag-code-mcp`, a new `internal/diagnose` | the `-diagnose` flag, the summary and its test |
| `.github/ISSUE_TEMPLATE/` | the two forms |
| `.github/workflows/` | the Action that checks the issues |
| `KNOWN-LIMITATIONS.md` | the page with the known limits |

## Open questions

- Should the summary also be available through `rag_server_info`? An agent without
  a shell could then get it, but not while the server is down.
- Are 50 log lines enough for indexing problems, or should it be all lines of the
  last run?
- Would a GitHub Discussions category be a better place for these reports than
  issues?
