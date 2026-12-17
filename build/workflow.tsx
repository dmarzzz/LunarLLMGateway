/** @jsxImportSource smithers-orchestrator */
/**
 * LunarLLMGateway build: the Smithers workflow (pattern from ~/orbital-fleet-build).
 *
 *   front-brief (verify the box and toolchains)
 *   Approval (skippable: dmarz asked to ship it all in one go)
 *   Stage 0..4: each goal = research -> plan -> ReviewLoop[correctness, security, empirical] -> checks
 *   Panel (consensus, 2 of 3) over the whole change set
 *   deploy: long-running user services on orbital-one (the pretend TEE)
 *   post-deploy health (objective commands)
 *   HumanTask: dmarz reviews
 *
 * Validation layers: Zod-validated outputs; per-goal 3-lens review loop; per-goal
 * objective checks (real exit codes); the e2e goals (payment + settlement + reply,
 * direct and over Tor); final consensus panel; post-deploy health.
 */
import { ReviewLoop, Panel, HumanTask } from "smithers-orchestrator";
import { Workflow, Task, Approval, Sequence, Parallel, outputs, smithers } from "./smithers.ts";
import { ROOT, researcher, planner, implementer, reviewers, finalPanelists, moderator } from "./agents.ts";
import { STAGES, FINAL_REVIEW_PROMPT, DEPLOY, type Goal, type Stage } from "./goals.ts";

const bullets = (xs?: string[]) => (xs && xs.length ? xs.map((x) => `- ${x}`).join("\n") : "- (none)");

// Objective checks as a compute task: real shell exit codes, never throws.
const runChecks =
  (goalId: string, checks: { id: string; command?: string; label?: string }[]) => async () => {
    const { exec } = await import("node:child_process");
    const { promisify } = await import("node:util");
    const pexec = promisify(exec);
    const results: { id: string; ok: boolean; detail: string }[] = [];
    for (const c of checks) {
      if (!c.command) {
        results.push({ id: c.id, ok: true, detail: c.label ?? "no command" });
        continue;
      }
      try {
        const { stdout } = await pexec(c.command, {
          timeout: 3_600_000,
          maxBuffer: 50 * 1024 * 1024,
          shell: "/bin/bash",
          cwd: ROOT,
        });
        results.push({ id: c.id, ok: true, detail: String(stdout ?? "").trim().slice(-400) });
      } catch (e: any) {
        results.push({
          id: c.id,
          ok: false,
          detail: String(e?.stderr || e?.stdout || e?.message || e).trim().slice(-800),
        });
      }
    }
    return { goal_id: goalId, passed: results.every((r) => r.ok), results };
  };

function goalPipeline(g: Goal, ctx: any) {
  const head =
    `Goal ${g.id}: ${g.title}\n` +
    `Paths this goal owns (only these may be created/changed/committed): ${g.owns.join(", ")}\n\n` +
    `Intent:\n${g.intent}\n\n` +
    `Acceptance criteria:\n${bullets(g.acceptance)}\n\n` +
    `Objective checks that will run afterwards (from the repo root on the Mac):\n` +
    bullets(g.checks.map((c) => `${c.label ?? c.id}: ${c.command ?? "(none)"}`));

  const research = ctx.outputMaybe(outputs.research, { nodeId: `${g.id}:research` });
  const researchNote = research
    ? `\n\nResearch note:\nsummary: ${research.summary}\nconstraints:\n${bullets(research.constraints)}\n` +
      `files to touch:\n${bullets(research.files_to_touch)}\ninterfaces:\n${bullets(research.interfaces)}\n` +
      `risks:\n${bullets(research.risks)}`
    : "";
  const plan = ctx.outputMaybe(outputs.plan, { nodeId: `${g.id}:plan` });
  const planNote = plan
    ? `\n\nPlan:\nsteps:\n${bullets(plan.steps)}\nvalidation_commands:\n${bullets(plan.validation_commands)}\n` +
      `acceptance_criteria:\n${bullets(plan.acceptance_criteria)}`
    : "";
  const lastChecks = ctx.outputMaybe(outputs.checkVerdict, { nodeId: `${g.id}:checks` });

  return (
    <Sequence key={g.id}>
      <Task id={`${g.id}:research`} agent={researcher} output={outputs.research} label={`research:${g.id}`}>
        {`${head}\n\nResearch ONLY what this goal needs. Emit the research schema with goal_id="${g.id}". Do not edit.`}
      </Task>

      <Task id={`${g.id}:plan`} agent={planner} output={outputs.plan} label={`plan:${g.id}`}>
        {`${head}${researchNote}\n\nEmit the plan schema with goal_id="${g.id}". validation_commands must be ` +
          `concrete and runnable from the repo root (use scripts/ob for anything on orbital-one) and must ` +
          `include every objective check listed above.`}
      </Task>

      <ReviewLoop
        id={`${g.id}:build`}
        producer={implementer}
        reviewer={reviewers}
        produceOutput={outputs.implementation}
        reviewOutput={outputs.review}
        maxIterations={5}
        onMaxReached="return-last"
      >
        {`${head}${planNote}\n\nImplement this goal end to end following the plan. Run every validation ` +
          `command and every objective check yourself and fix all failures before reporting. Commit only the ` +
          `owned paths when done. Emit the implementation schema with goal_id="${g.id}". The review panel ` +
          `(correctness, security, empirical) will re-run the checks: resolve every blocking issue it raises.` +
          (lastChecks && !lastChecks.passed
            ? `\n\nA previous objective check run FAILED:\n${JSON.stringify(lastChecks.results, null, 1)}`
            : "")}
      </ReviewLoop>

      <Task id={`${g.id}:checks`} output={outputs.checkVerdict} label={`checks:${g.id}`}>
        {runChecks(g.id, g.checks)}
      </Task>
    </Sequence>
  );
}

function renderStage(s: Stage, ctx: any) {
  const pipes = s.goals.map((g) => goalPipeline(g, ctx));
  return s.parallel ? (
    <Parallel key={s.name} maxConcurrency={3}>
      {pipes}
    </Parallel>
  ) : (
    <Sequence key={s.name}>{pipes}</Sequence>
  );
}

const DEPLOY_PROMPT =
  `Deploy LunarLLMGateway on ${DEPLOY.host} as the pretend TEE, so other people can use it over Tor.\n` +
  `1. Write systemd --user units (deploy/local/systemd/lunargw-stack.service running scripts/stack-up.sh in ` +
  `foreground/supervised form or a supervisor script, and lunargw-onion.service for the Tor instance), install ` +
  `them into ~/.config/systemd/user on orbital-one with scripts/ob, daemon-reload, enable --now. Linger is on. ` +
  `Do not touch the existing lunarproxy-* units or anything outside our own units and run/.\n` +
  `2. Make sure scripts/e2e-tor.sh supports --against-running (use the live services and the published onion ` +
  `instead of starting fresh ones); add it if missing, commit it.\n` +
  `3. Run every health command and record results:\n${bullets(DEPLOY.healthCmds)}\n` +
  `4. If anything fails, fix it; if it cannot be fixed, stop and disable our units so the box is back to how ` +
  `it was, and set deployed=false, rollback_performed=true with a clear note.\n` +
  `5. Print the onion address and the path of run/deploy/lunar-onion.json in notes.\n` +
  `Emit the deploy schema; deployed=true only if every health command passed.`;

export default smithers((ctx) => {
  const e2e = ctx.outputMaybe(outputs.checkVerdict, { nodeId: "g3a-e2e:checks" });
  const e2eFailed = e2e !== undefined && e2e.passed === false;
  const dep = ctx.outputMaybe(outputs.deploy, { nodeId: "deploy" });

  const reviewPrompt =
    `LunarLLMGateway is built.\n` +
    `Deploy: ${dep ? (dep.deployed ? `LIVE on orbital-one. ${dep.notes}` : `NOT deployed: ${dep.notes}`) : "pending"}\n` +
    `Repo: ${ROOT} (branch worktree-build-gateway), fork: third_party/zkapi branch lunar.\n` +
    `Review the README trust model and docs/USING.md, try the onion endpoint, and reply with the ux schema: ` +
    `approved + polish_notes (each a concrete follow-up).`;

  return (
    <Workflow name="lunar-llm-gateway-build">
      <Sequence>
        <Task id="front-brief" agent={researcher} output={outputs.research} label="front-brief">
          {`Pre-build readiness check, change nothing. Confirm: \`scripts/ob 'node --version; anvil --version; ` +
            `go version; cargo --version; ls ~/.local/opt/node24/bin/node; curl -s 127.0.0.1:11434/api/tags | head -c 300'\` ` +
            `works (Node 24, Foundry, Go, Rust, Ollama with qwen2.5:7b up); third_party/zkapi is on branch lunar at ` +
            `cb8c379; DESIGN.md and docs/VERIFIER_SPEC.md exist. Emit the research schema (goal_id="front-brief") ` +
            `with any blocker in risks.`}
        </Task>

        <Approval
          id="front-gate"
          output={outputs.gate}
          onDeny="fail"
          skipIf={ctx.input.skipFrontGate}
          request={{
            title: "Start the LunarLLMGateway build",
            summary: "Build keyd, the zkapi fork's custom network, attest, the local chain + operator stack, e2e (direct and Tor), packaging and docs; deploy on orbital-one.",
            metadata: { repo: ROOT },
          }}
        />

        {STAGES.map((s) => renderStage(s, ctx))}

        <Panel
          id="final-review"
          panelists={finalPanelists}
          moderator={moderator}
          panelistOutput={outputs.panelReview}
          moderatorOutput={outputs.panelVerdict}
          strategy="consensus"
          minAgree={2}
          maxConcurrency={3}
        >
          {FINAL_REVIEW_PROMPT}
        </Panel>

        <Task id="deploy" agent={implementer} output={outputs.deploy} label="deploy:orbital-one" skipIf={e2eFailed}>
          {DEPLOY_PROMPT}
        </Task>

        <Task id="post-deploy-health" output={outputs.checkVerdict} label="post-deploy-health" skipIf={e2eFailed}>
          {runChecks("post-deploy-health", DEPLOY.healthCmds.map((c, i) => ({ id: `health-${i}`, command: c })))}
        </Task>

        <HumanTask id="dmarz-review" output={outputs.ux} prompt={reviewPrompt} />
      </Sequence>
    </Workflow>
  );
});
