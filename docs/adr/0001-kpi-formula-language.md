# ADR 0001: A small, hand-written KPI formula language

**Status:** accepted · **Step:** 1

## Context
KPIs must be configurable without recompiling: `conversion_rate = orders / sessions`, `aov = revenue / orders`. Root cause analysis also needs to evaluate the *same* KPI on counterfactual aggregates (the total with one segment swapped for its expected values).

## Decision
A tiny expression language over aggregates: `sum`, `avg`, `min`, `max`, `count`, `safe_div`, `+ - * /`, parentheses and unary minus. It uses a hand-written lexer and a recursive-descent parser (one function per grammar rule), with no parser generator.

* Formulas are evaluated against an `Env` interface (`Sum`, `Count`), so any aggregate (a window, a segment, a counterfactual) can be scored. `min`/`max` need the optional `Extremes` interface, because they are not linear and cannot be evaluated on subtracted aggregates.
* `/` by zero returns **NaN**, meaning "no data". `safe_div` returns 0, for KPIs where empty should read as zero.
* Constants are folded at parse time, and the canonical `String()` uses minimal parentheses. A fuzz test guarantees `Parse(String())` is stable.
* Errors are `*SyntaxError` values with a rune position and a caret snippet.
* Input is capped at 4,096 characters and 128 nesting levels, so hostile input cannot exhaust the stack.

## Consequences
* (+) No dependency on any parser library, around 400 lines in total, and evaluation takes ~30 ns.
* (+) Works for ratios in root cause, because evaluation is generic over `Env`.
* (−) No variables or conditionals. Folding reassociates constants (`(c1*x)*c2 → (c1*c2)*x`), which can differ in the last floating-point bit.
