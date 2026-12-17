/**
 * Smithers schema + bound API for the LunarLLMGateway build.
 *
 * `createSmithers(schema)` registers a Zod schema per output "table" and returns
 * the schema-bound builder. Every Task writes a validated row to its table; a
 * schema-mismatch makes the agent retry with the validation error as feedback —
 * this is the first layer of the "no doubt it works" validation the build needs.
 *
 * Output tables are append-only: many nodes write to the same table (one row per
 * nodeId/iteration). We read specific rows back with ctx.outputMaybe(table, { nodeId }).
 */
import { z } from "zod";
import { createSmithers, approvalDecisionSchema } from "smithers-orchestrator";

export const schema = {
  /** Workflow input (seeded via `--input`, all optional with defaults). */
  input: z.object({
    operator: z.string().default("dmarz"),
    // When true, the autonomous middle runs without re-confirming the brief.
    skipFrontGate: z.boolean().default(false),
  }),

  /** Front human gate — reuses Smithers' own approval decision shape so the
   *  Approval node's write always validates. */
  gate: approvalDecisionSchema,

  /** Per-goal research note (scoped: only what the goal needs). */
  research: z.object({
    goal_id: z.string(),
    summary: z.string(),
    constraints: z.array(z.string()).default([]),
    files_to_touch: z.array(z.string()).default([]),
    interfaces: z.array(z.string()).default([]),
    risks: z.array(z.string()).default([]),
  }),

  /** Per-goal plan with explicit, machine-checkable acceptance + validation. */
  plan: z.object({
    goal_id: z.string(),
    steps: z.array(z.string()),
    files: z.array(z.string()).default([]),
    acceptance_criteria: z.array(z.string()).default([]),
    validation_commands: z.array(z.string()).default([]),
  }),

  /** Producer output of the per-goal ReviewLoop (the actual work). */
  implementation: z.object({
    goal_id: z.string(),
    summary: z.string(),
    files_changed: z.array(z.string()).default([]),
    commands_run: z.array(z.string()).default([]),
    notes: z.string().default(""),
  }),

  /** Reviewer output of the per-goal ReviewLoop. MUST include `approved`. */
  review: z.object({
    approved: z.boolean(),
    lens_findings: z
      .array(
        z.object({
          lens: z.string(),
          severity: z.enum(["low", "medium", "high"]).default("low"),
          issue: z.string(),
        }),
      )
      .default([]),
    blocking_issues: z.array(z.string()).default([]),
    suggestions: z.array(z.string()).default([]),
  }),

  /** Objective, command-driven validation verdict (go build/test/vet, etc.). */
  checkVerdict: z.object({
    goal_id: z.string().default(""),
    passed: z.boolean(),
    results: z
      .array(
        z.object({
          id: z.string(),
          ok: z.boolean(),
          detail: z.string().default(""),
        }),
      )
      .default([]),
  }),

  /** Final whole-system Panel: one row per panelist lens. MUST include `approved`. */
  panelReview: z.object({
    approved: z.boolean(),
    lens: z.string().default(""),
    issues: z.array(z.string()).default([]),
  }),

  /** Final whole-system Panel: moderator synthesis. MUST include `approved`. */
  panelVerdict: z.object({
    approved: z.boolean(),
    summary: z.string(),
    blocking: z.array(z.string()).default([]),
  }),

  /** Full local end-to-end suite verdict (build everything, run it, assert). */
  e2e: z.object({
    passed: z.boolean(),
    summary: z.string(),
    failures: z.array(z.string()).default([]),
  }),

  /** Autonomous deploy result (Saga action). */
  deploy: z.object({
    deployed: z.boolean(),
    host: z.string().default("orbital-one"),
    steps: z.array(z.string()).default([]),
    rollback_performed: z.boolean().default(false),
    notes: z.string().default(""),
  }),

  /** Pre-deploy preview: the HTML page + structured change set the operator reviews. */
  preview: z.object({
    path: z.string(),
    summary: z.string(),
    repos_changed: z
      .array(
        z.object({
          repo: z.string(),
          files_changed: z.number().default(0),
          summary: z.string().default(""),
        }),
      )
      .default([]),
    will_deploy: z.array(z.string()).default([]),
    health_checks: z.array(z.string()).default([]),
  }),

  /** Post-deploy health check against the LIVE box. MUST include `healthy`. */
  health: z.object({
    healthy: z.boolean(),
    panels_ok: z.array(z.string()).default([]),
    http_code: z.number().default(0),
    summary: z.string().default(""),
  }),

  /** End human gate — UX review / polish only. */
  ux: z.object({
    approved: z.boolean(),
    polish_notes: z.array(z.string()).default([]),
  }),
};

export const api = createSmithers(schema);

export const {
  Workflow,
  Task,
  Approval,
  Sequence,
  Parallel,
  Branch,
  Loop,
  Worktree,
  smithers,
  outputs,
} = api;
