# GitHub Issues — single actionable backlog

Search open and closed issues and PRs first. Use exactly one type, priority and area label. Each issue records outcome, scope/invariants, concrete acceptance and optional authoritative sources/dependencies. Epics group independently deliverable outcomes using native subissues; native dependencies express blockers where supported. No parallel task ledger.

Use Refs OWNER/REPO#NUMBER when merge does not meet full acceptance; Closes OWNER/REPO#NUMBER only when merge satisfies all criteria. Verify final diff, tests and architectural changes, and separately verify operational gates. Close completed with evidence; not planned only with reason/successor. Keep externally blocked acceptance open with next concrete action. Epics close only when required children and parent acceptance are satisfied. Use gh issue view/list/search and gh api for native subissues/dependencies.

