/** @jsxImportSource smithers-orchestrator */
/**
 * LunarLLMGateway build, second half. Replaces the rest of workflow.tsx.
 *
 * Why: smithers 0.25.4's <ReviewLoop> hardcodes until={false} (always runs every
 * iteration), treats a reviewer array as a retry-fallback chain (only the first
 * lens ran), and gives neither side the goal or the findings. ReviewFix below
 * runs all three lenses in parallel, hands their blocking issues to the fixer,
 * and exits on the first round where all three approve.
 *
 *   keyd, fork, attest: the security + empirical review they never got
 *   then stack + e2e, then onion (these own the live ports, so one at a time)
 *   packaging runs alongside; docs after everything it describes
 *   final whole-system ReviewFix -> full checks -> deploy (gated) -> health -> dmarz
 */
import { HumanTask } from "smithers-orchestrator";
import { Workflow, Task, Sequence, Parallel, Loop, outputs, smithers } from "./smithers.ts";
import { ROOT, implementer, reviewerCorrectness, reviewerSecurity, reviewerRunsIt } from "./agents.ts";
import { STAGES, FINAL_REVIEW_PROMPT, DEPLOY, type Goal } from "./goals.ts";

const LENSES = [
  { id: "correctness", agent: reviewerCorrectness },
  { id: "security", agent: reviewerSecurity },
  { id: "runs-it", agent: reviewerRunsIt },
];

const all = STAGES.flatMap((s) => s.goals);
const goal = (id: string): Goal => {
  const g = all.find((x) => x.id === id);
  if (!g) throw new Error(`no goal ${id}`);
  return g;
};
const merge = (id: string, title: string, ids: string[]): Goal => {
  const gs = ids.map(goal);
  return {
    id,
    title,
    owns: [...new Set(gs.flatMap((g) => g.owns))],
    intent: gs.map((g) => `[${g.id}] ${g.intent}`).join("\n\n"),
    acceptance: gs.flatMap((g) => g.acceptance),
    checks: gs.flatMap((g) => g.checks.map((c) => ({ ...c, id: `${g.id}-${c.id}` }))),
  };
};

const KEYD = { ...goal("g1a-keyd"), id: "r-keyd" };
const FORK = { ...goal("g1b-fork-custom-network"), id: "r-fork" };
const ATTEST = { ...goal("g1c-attest"), id: "r-attest" };
const STACK = merge("r-stack", "Chain, operator stack and e2e", ["g2a-chain", "g2b-stack", "g3a-e2e"]);
const ONION = { ...goal("g3b-onion"), id: "r-onion" };
const PACKAGING = { ...goal("g4a-phala-packaging"), id: "n-packaging" };
const DOCS = { ...goal("g4b-docs"), id: "n-docs" };
const byCheck = (g: Goal, id: string) => g.checks.filter((c) => c.id === id);
const FINAL: Goal = {
  id: "final",
  title: "Whole system",
  owns: ["any path in the repo, and third_party/zkapi on branch lunar"],
  intent: FINAL_REVIEW_PROMPT,
  acceptance: ["every acceptance criterion in build/goals.ts holds", "the docs match the code"],
  checks: [
    ...KEYD.checks,
    ...FORK.checks,
    ...byCheck(goal("g3a-e2e"), "e2e"),
    ...byCheck(goal("g3b-onion"), "e2e-tor"),
  ],
};

const bullets = (xs: string[]) => (xs.length ? xs.map((x) => `- ${x}`).join("\n") : "- (none)");

const brief = (g: Goal) =>
  `Goal ${g.id}: ${g.title}\nPaths this goal owns: ${g.owns.join(", ")}\n\nIntent:\n${g.intent}\n\n` +
  `Acceptance criteria:\n${bullets(g.acceptance)}\n\nObjective checks (run from the Mac):\n` +
  bullets(g.checks.map((c) => `${c.label ?? c.id}: ${c.command ?? "(none)"}`));

const reviewId = (g: Goal, lens: string) => `${g.id}:review-${lens}`;

/** Latest row per lens; complete only when all three come from the same round. */
function verdict(ctx: any, g: Goal) {
  const rows = LENSES.map((l) => ({ lens: l.id, row: ctx.latest(outputs.review, reviewId(g, l.id)) as any }));
  const sameRound = rows.every((r) => r.row && Number(r.row.iteration) === Number(rows[0].row?.iteration));
  const approved = sameRound && rows.every((r) => r.row.approved === true || r.row.approved === 1);
  const list = (v: any): string[] => (Array.isArray(v) ? v : typeof v === "string" && v ? JSON.parse(v) : []);
  const blocking = rows.flatMap((r) =>
    r.row && !(r.row.approved === true || r.row.approved === 1)
      ? (list(r.row.blocking_issues).length ? list(r.row.blocking_issues) : ["not approved, no issue given"]).map(
          (b) => `[${r.lens}] ${b}`,
        )
      : [],
  );
  return { approved, blocking };
}

function ReviewFix(g: Goal, ctx: any, rounds: number, live: boolean) {
  const v = verdict(ctx, g);
  const boxRule = live
    ? "Only the runs-it reviewer may start, stop or test the live stack on orbital-one; the other two read code and may run unit tests."
    : "Do NOT start, stop or test the live stack on orbital-one (another goal owns it now); unit tests are fine.";
  return (
    <Loop key={`${g.id}:loop`} id={`${g.id}:loop`} until={v.approved} maxIterations={rounds} onMaxReached="return-last">
      <Sequence>
        <Parallel maxConcurrency={3}>
          {LENSES.map((l) => (
            <Task key={l.id} id={reviewId(g, l.id)} agent={l.agent} output={outputs.review} label={`${l.id}:${g.id}`}>
              {`${brief(g)}\n\nThe work is committed. Review its current state through your lens only. ${boxRule} ` +
                `Do not edit tracked files. approved=false only for issues that must be fixed before other people ` +
                `use this; put each one in blocking_issues with file:line and the concrete failure. Everything ` +
                `else goes in suggestions. Emit the review schema.`}
            </Task>
          ))}
        </Parallel>
        <Task id={`${g.id}:fix`} agent={implementer} output={outputs.implementation} label={`fix:${g.id}`} skipIf={v.approved}>
          {`${brief(g)}\n\nThe review panel blocked this goal. Resolve EVERY issue below with a code change and a ` +
            `test where it applies. If an issue is wrong, prove it in notes with file:line; "the checks pass" is ` +
            `not an answer.\n${bullets(v.blocking)}\n\n` +
            (live ? "" : "Do not start, stop or test the live stack on orbital-one; another goal owns it now. ") +
            `Re-run the checks you are allowed to run, commit only the owned paths, and emit the implementation ` +
            `schema with goal_id="${g.id}".`}
        </Task>
      </Sequence>
    </Loop>
  );
}

const Build = (g: Goal) => (
  <Task key={`${g.id}:build`} id={`${g.id}:build`} agent={implementer} output={outputs.implementation} label={`build:${g.id}`}>
    {`${brief(g)}\n\nImplement this goal end to end, reading what the other goals already built. Do not start, stop ` +
      `or test the live stack on orbital-one. Run the checks, commit only the owned paths, and emit the ` +
      `implementation schema with goal_id="${g.id}".`}
  </Task>
);

// Objective checks: real shell exit codes, never throws.
const runChecks = (goalId: string, checks: Goal["checks"]) => async () => {
  const { exec } = await import("node:child_process");
  const { promisify } = await import("node:util");
  const pexec = promisify(exec);
  const results: { id: string; ok: boolean; detail: string }[] = [];
  for (const c of checks) {
    if (!c.command) continue;
    try {
      const { stdout } = await pexec(c.command, { timeout: 3_600_000, maxBuffer: 50 * 1024 * 1024, shell: "/bin/bash", cwd: ROOT });
      results.push({ id: c.id, ok: true, detail: String(stdout ?? "").trim().slice(-400) });
    } catch (e: any) {
      results.push({ id: c.id, ok: false, detail: String(e?.stderr || e?.stdout || e?.message || e).trim().slice(-800) });
    }
  }
  return { goal_id: goalId, passed: results.length > 0 && results.every((r) => r.ok), results };
};

const DEPLOY_PROMPT =
  `Deploy LunarLLMGateway on ${DEPLOY.host} as the pretend TEE, so other people can use it over Tor.\n` +
  `1. Write systemd --user units in deploy/local/systemd: lunargw-stack.service (runs scripts/stack-up.sh ` +
  `supervised) and lunargw-onion.service (the Tor instance). Install them into ~/.config/systemd/user on ` +
  `orbital-one with scripts/ob, daemon-reload, enable --now. Linger is on. Do not touch the existing ` +
  `lunarproxy-* units or anything outside our own units and run/. Keep the onion address stable across restarts.\n` +
  `2. Make sure scripts/e2e-tor.sh supports --against-running (use the live services and the published onion); ` +
  `add it if missing. Commit your changes, no push.\n` +
  `3. Run every health command and record the results:\n${bullets(DEPLOY.healthCmds)}\n` +
  `4. If anything fails, fix it. If it cannot be fixed, stop and disable our units, set deployed=false and ` +
  `rollback_performed=true, and say why.\n` +
  `5. Put the onion address and the path of run/deploy/lunar-onion.json in notes.\n` +
  `Emit the deploy schema; deployed=true only if every health command passed.`;

export default smithers((ctx) => {
  const finalChecks = ctx.outputMaybe(outputs.checkVerdict, { nodeId: "final:checks" });
  const v = verdict(ctx, FINAL);
  // Undecided counts as allowed so the graph renders; Sequence order means both are known by deploy time.
  const blocked = finalChecks !== undefined && !(v.approved && finalChecks.passed);
  const dep = ctx.outputMaybe(outputs.deploy, { nodeId: "deploy" });

  return (
    <Workflow name="lunar-llm-gateway-finish">
      <Sequence>
        <Parallel maxConcurrency={5}>
          <Sequence>
            <Parallel maxConcurrency={3}>
              {ReviewFix(KEYD, ctx, 4, false)}
              {ReviewFix(FORK, ctx, 4, false)}
              {ReviewFix(ATTEST, ctx, 4, false)}
            </Parallel>
            {ReviewFix(STACK, ctx, 4, true)}
            {ReviewFix(ONION, ctx, 4, true)}
          </Sequence>
          <Sequence>
            {Build(PACKAGING)}
            {ReviewFix(PACKAGING, ctx, 4, false)}
          </Sequence>
        </Parallel>
        {Build(DOCS)}
        {ReviewFix(DOCS, ctx, 4, false)}
        {ReviewFix(FINAL, ctx, 4, true)}
        <Task id="final:checks" output={outputs.checkVerdict} label="final:checks">
          {runChecks("final", FINAL.checks)}
        </Task>
        <Task id="deploy" agent={implementer} output={outputs.deploy} label="deploy:orbital-one" skipIf={blocked}>
          {DEPLOY_PROMPT}
        </Task>
        <Task id="post-deploy-health" output={outputs.checkVerdict} label="post-deploy-health" skipIf={blocked}>
          {runChecks("post-deploy-health", DEPLOY.healthCmds.map((c, i) => ({ id: `health-${i}`, command: c })))}
        </Task>
        <HumanTask
          id="dmarz-review"
          output={outputs.ux}
          prompt={
            `LunarLLMGateway is built.\n` +
            `Deploy: ${dep ? `${dep.deployed ? "LIVE on orbital-one" : "NOT deployed"}. ${dep.notes}` : "skipped (final review or checks did not pass)"}\n` +
            `Open blocking issues:\n${bullets(v.blocking)}\nRepo: ${ROOT}\n` +
            `Reply with the ux schema: approved + polish_notes.`
          }
        />
      </Sequence>
    </Workflow>
  );
});
