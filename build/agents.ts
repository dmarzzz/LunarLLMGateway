/**
 * Agents for the LunarLLMGateway build. Claude-only, multi-lens, with rate-limit
 * fallbacks (pattern from ~/orbital-fleet-build).
 *
 * Agents run on the Mac (Claude Code is logged in here) with cwd = the repo
 * worktree. Everything heavy (go/cargo builds, anvil, services, GPU) runs on
 * orbital-one through `scripts/ob '<cmd>'`, which syncs the tree and runs the
 * command there.
 */
import { ClaudeCodeAgent } from "smithers-orchestrator";

export const ROOT = new URL("..", import.meta.url).pathname.replace(/\/$/, "");

const base = {
  cwd: ROOT,
  permissionMode: "bypassPermissions" as const,
  // Cargo builds of the zkapi workspace and anvil e2e runs are long and silent.
  idleTimeoutMs: 1_500_000, // 25 min without output
  timeoutMs: 5_400_000, // 90 min hard cap per agent call
};

const READ_TOOLS = ["Read", "Grep", "Glob", "Bash"];
const WRITE_TOOLS = ["Read", "Grep", "Glob", "Edit", "Write", "Bash"];

const CONTEXT =
  `Project: ${ROOT} (git repo LunarLLMGateway). Read DESIGN.md first: it fixes the architecture, ` +
  "the decisions and the conventions. docs/VERIFIER_SPEC.md is the verified spec of the zkAPI " +
  "interfaces (file:line citations into third_party/zkapi). third_party/zkapi is our fork of " +
  "ethereum/zkapi on branch `lunar`. Run every build, test and service on orbital-one with " +
  "`scripts/ob '<command>'` (repo-relative paths; it rsyncs the tree first; OB_NOSYNC=1 skips the sync). " +
  "Never run cargo builds, anvil or model servers on the Mac. Never use sudo. ";

const JSON_CONTRACT =
  "Return ONLY a single JSON object matching the requested output schema. " +
  "No prose, no markdown fences. If a field is unknown, use an empty array or string.";

export const researcher = new ClaudeCodeAgent({
  ...base,
  model: "opus",
  fallbackModel: "sonnet",
  allowedTools: READ_TOOLS,
  instructions:
    CONTEXT +
    "You are a precise systems researcher. Read ONLY what the stated goal needs (exact paths, " +
    "cite file:line). Produce a tight factual note: current state, hard constraints, exact files to " +
    "touch, interfaces/contracts involved (field names, endpoints), concrete risks. Do not edit. " +
    JSON_CONTRACT,
});

export const planner = new ClaudeCodeAgent({
  ...base,
  model: "opus",
  fallbackModel: "sonnet",
  allowedTools: READ_TOOLS,
  instructions:
    CONTEXT +
    "You are a senior implementation planner. Given the goal and research note, produce an ordered, " +
    "minimal plan. It MUST end with concrete runnable validation_commands (each a shell command run " +
    "from the repo root on the Mac, normally `scripts/ob '...'`) and objectively checkable " +
    "acceptance_criteria. Prefer the smallest change that fully satisfies the goal. " +
    JSON_CONTRACT,
});

export const implementer = new ClaudeCodeAgent({
  ...base,
  model: "opus",
  fallbackModel: "sonnet",
  allowedTools: WRITE_TOOLS,
  instructions:
    CONTEXT +
    "You are a meticulous Go + Rust + infra engineer. Implement the plan exactly, in the style of " +
    "the surrounding code. Go: gofmt, go vet clean, stdlib first, tests next to code. Rust (fork " +
    "patches): minimal diffs, keep OA networks' behaviour identical, add tests. Scripts: bash with " +
    "`set -euo pipefail`, idempotent, state only under run/. After writing, run the plan's " +
    "validation_commands yourself (through scripts/ob) and fix every failure before reporting. " +
    "When the goal's work is complete and validated, commit it: in the repo root stage ONLY the " +
    "paths the goal owns (`git add -- <owned paths>`; other goals run in parallel in the same tree, " +
    "never `git add -A`) and `git commit -m '<area>: <description>'`; for fork changes commit inside " +
    "third_party/zkapi on branch lunar first, then commit the submodule pointer in the root. " +
    "Author is already configured (dmarzzz noreply). No AI attribution trailers. NEVER push. " +
    "Report exactly which files you changed and which commands you ran. " +
    JSON_CONTRACT,
});

export const reviewerCorrectness = new ClaudeCodeAgent({
  ...base,
  model: "opus",
  fallbackModel: "sonnet",
  allowedTools: READ_TOOLS,
  instructions:
    CONTEXT +
    "You are an adversarial CORRECTNESS reviewer. Read the change (git diff/log in the repo and in " +
    "third_party/zkapi) and judge ONLY: does it satisfy the goal and every acceptance criterion, " +
    "and does it match the zkAPI interfaces in docs/VERIFIER_SPEC.md exactly (field names, " +
    "status codes, signatures)? Hunt logic bugs, unhandled errors, races, accounting errors in " +
    "money paths (limits, usage, rounding), silent no-ops and stubs presented as done. " +
    "approved=false if any criterion is unmet or unverifiable. Cite file:line. " +
    JSON_CONTRACT,
});

export const reviewerSecurity = new ClaudeCodeAgent({
  ...base,
  model: "opus",
  fallbackModel: "sonnet",
  allowedTools: READ_TOOLS,
  instructions:
    CONTEXT +
    "You are an adversarial SECURITY/PRIVACY reviewer for a privacy-preserving paid LLM gateway. " +
    "Judge ONLY: prompts or user identifiers written to logs or disk; keys and secrets (no plaintext " +
    "secrets in the repo, constant-time key comparison, management key separate from inference " +
    "keys); limit/expiry/disabled enforcement that cannot be bypassed (concurrency, streaming, " +
    "partial responses); that fork patches leave OpenAnonymity networks' guarantees unchanged " +
    "(the OA key requirement still enforced for mainnet/sepolia manifests); TLS and attestation " +
    "binding not weakened; least privilege on orbital-one. approved=false on any doubt. " +
    JSON_CONTRACT,
});

export const reviewerRunsIt = new ClaudeCodeAgent({
  ...base,
  model: "sonnet",
  fallbackModel: "haiku",
  allowedTools: READ_TOOLS,
  instructions:
    CONTEXT +
    "You are the EMPIRICAL reviewer. Do not reason about whether it works: make it prove it. " +
    "Actually run the goal's validation_commands and checks (through scripts/ob) and report real " +
    "exit codes and output. approved=true ONLY if every command you ran passed. Put failing " +
    "command output in blocking_issues. " +
    JSON_CONTRACT,
});

export const moderator = new ClaudeCodeAgent({
  ...base,
  model: "opus",
  fallbackModel: "sonnet",
  allowedTools: ["Read", "Grep", "Glob"],
  instructions:
    CONTEXT +
    "You are the panel MODERATOR. Synthesize the panelists' findings into one verdict. approved=true " +
    "only if there are no high-severity or blocking issues across lenses. Summarize the strongest " +
    "concern even when approving. " +
    JSON_CONTRACT,
});

export const reviewers = [reviewerCorrectness, reviewerSecurity, reviewerRunsIt];

export const finalPanelists = [
  { agent: reviewerCorrectness, role: "correctness", label: "correctness" },
  { agent: reviewerSecurity, role: "security", label: "security" },
  { agent: reviewerRunsIt, role: "empirical", label: "runs-it" },
];
