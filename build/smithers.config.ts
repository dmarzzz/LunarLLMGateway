/**
 * Pin the store backend so every CLI command (up / ps / approve / resume) uses
 * the SAME store. The run was started on SQLite (smithers.db); without this,
 * `ps`/`approve` default to PGlite and can't see the live run.
 */
export default {
  backend: "sqlite" as const,
};
