#!/usr/bin/env bun
/**
 * Deterministic Codemode vs. Native Tools Benchmark Suite (Layer 1)
 *
 * Measures tool call count, payload bytes, estimated context tokens (ceil(bytes/4)),
 * and wall-clock latency across 8 realistic developer workflows:
 *   S1: Cold repo orientation (raw ripwire vs lib.rw.orient)
 *   S2: Locate + open target function (ripwire --for + full read vs lib.rw.open)
 *   S3: Blast radius (ripwire --callers + --impact vs lib.rw.blast)
 *   S4: Multi-file grep + inspect (rg + full reads vs lib.grepSummary + lib.slices)
 *   S5: Large Markdown spec lookup (full doc read vs lib.sections)
 *   S6: Multi-repo git status + log (N git calls vs lib.git.multiStatus)
 *   S7: Multi-repo quality-delta gate (N raw ripwire vs lib.rw.multiCheck)
 *   S8: Mechanical multi-file search/replace preview (rg + full reads vs lib.batchReplace dry-run)
 *
 * Usage:
 *   bun bench/codemode-bench.ts [--workspace /path/to/ws] [--json]
 */

import fs from "node:fs";
import path from "node:path";

interface BenchSpec {
  workspace: string;
  repoDir: string;
  multiRepos: string[];
  symbol: string;
  locateTask: string;
  grepQuery: string;
  grepDir: string;
  markdownDoc: string;
  markdownHeading: string;
  replaceGlob: string;
  replaceFrom: string;
  replaceTo: string;
}

interface SideMetrics {
  calls: number;
  bytes: number;
  estTokens: number;
  ms: number;
  ok: boolean;
  note?: string;
}

interface ScenarioResult {
  id: string;
  name: string;
  baseline: SideMetrics;
  codemode: SideMetrics;
  tokenSavingsPct: number;
  callReduction: string;
}

function parseArgs(): { workspace: string; json: boolean } {
  let workspace = process.cwd();
  let json = false;
  for (let i = 2; i < process.argv.length; i++) {
    const a = process.argv[i]!;
    if (a === "--json") json = true;
    else if (a === "--workspace" && process.argv[i + 1]) {
      workspace = path.resolve(process.argv[++i]!);
    } else if (a.startsWith("--workspace=")) {
      workspace = path.resolve(a.slice("--workspace=".length));
    }
  }
  return { workspace, json };
}

function detectSpec(workspace: string): BenchSpec {
  // Self-benchmark when pointed at agy-codemode directly
  if (fs.existsSync(path.join(workspace, "Cargo.toml")) && fs.existsSync(path.join(workspace, "src", "tools", "git.rs"))) {
    return {
      workspace,
      repoDir: ".",
      multiRepos: ["."],
      symbol: "create_git_tools",
      locateTask: "create_git_tools",
      grepQuery: "PathPolicy",
      grepDir: "src",
      markdownDoc: "README.md",
      markdownHeading: "Highlights|CLI Usage",
      replaceGlob: "src/**/*.rs",
      replaceFrom: "CodemodeTool",
      replaceTo: "CodemodeToolV2",
    };
  }
  // Generic single-repo fallback
  const md = ["README.md", "AGENTS.md"].find((f) => fs.existsSync(path.join(workspace, f))) ?? "README.md";
  return {
    workspace,
    repoDir: ".",
    multiRepos: ["."],
    symbol: "main",
    locateTask: "main entry",
    grepQuery: "return",
    grepDir: ".",
    markdownDoc: md,
    markdownHeading: ".*",
    replaceGlob: "**/*",
    replaceFrom: "TODO",
    replaceTo: "DONE",
  };
}

function runSync(cmd: string[], cwd: string): { stdout: string; stderr: string; code: number; ms: number } {
  const t0 = performance.now();
  const proc = Bun.spawnSync(cmd, { cwd, stdout: "pipe", stderr: "pipe" });
  const ms = Math.round(performance.now() - t0);
  return {
    stdout: new TextDecoder().decode(proc.stdout),
    stderr: new TextDecoder().decode(proc.stderr),
    code: proc.exitCode,
    ms,
  };
}

function readFileBytes(absPath: string): { bytes: number; ms: number; ok: boolean } {
  const t0 = performance.now();
  try {
    const buf = fs.readFileSync(absPath);
    return { bytes: buf.byteLength, ms: Math.round(performance.now() - t0), ok: true };
  } catch {
    return { bytes: 0, ms: Math.round(performance.now() - t0), ok: false };
  }
}

function cmCall(workspace: string, js: string): SideMetrics {
  const r = runSync(["cm", "run", "--workspace", workspace, js], workspace);
  const bytes = Buffer.byteLength(r.stdout, "utf8");
  return {
    calls: 1,
    bytes,
    estTokens: Math.ceil(bytes / 4),
    ms: r.ms,
    ok: r.code === 0 && !r.stdout.includes("=== Error ==="),
    note: r.code !== 0 ? r.stderr.trim().slice(0, 80) : undefined,
  };
}

function sumBaseline(parts: Array<{ bytes: number; ms: number; ok: boolean }>): SideMetrics {
  const bytes = parts.reduce((a, p) => a + p.bytes, 0);
  const ms = parts.reduce((a, p) => a + p.ms, 0);
  return {
    calls: parts.length,
    bytes,
    estTokens: Math.ceil(bytes / 4),
    ms,
    ok: parts.every((p) => p.ok),
  };
}

function runSuite(spec: BenchSpec): ScenarioResult[] {
  const ws = spec.workspace;
  const results: ScenarioResult[] = [];

  const record = (id: string, name: string, baseline: SideMetrics, codemode: SideMetrics) => {
    const pct = baseline.estTokens > 0
      ? Math.round(((baseline.estTokens - codemode.estTokens) / baseline.estTokens) * 1000) / 10
      : 0;
    results.push({
      id,
      name,
      baseline,
      codemode,
      tokenSavingsPct: pct,
      callReduction: `${baseline.calls} -> ${codemode.calls}`,
    });
  };

  // S1: Cold repo orientation
  {
    const raw = runSync(["ripwire", spec.repoDir, "--max-tokens=2000"], ws);
    const base = sumBaseline([{ bytes: Buffer.byteLength(raw.stdout), ms: raw.ms, ok: raw.code === 0 }]);
    const cm = cmCall(ws, `return lib.rw.orient(${JSON.stringify(spec.repoDir)});`);
    record("S1", "Repo orientation (map)", base, cm);
  }

  // S2: Locate + open target function (baseline: ripwire --for + full file read of top hit)
  {
    const loc = runSync(["ripwire", spec.repoDir, `--for=${spec.locateTask}`], ws);
    const m = loc.stdout.match(/\bp="([^"]+)"/);
    const hitFile = m ? path.join(ws, spec.repoDir, m[1]!) : "";
    const parts = [{ bytes: Buffer.byteLength(loc.stdout), ms: loc.ms, ok: loc.code === 0 }];
    if (hitFile && fs.existsSync(hitFile)) {
      parts.push(readFileBytes(hitFile));
    }
    const base = sumBaseline(parts);
    const cm = cmCall(ws, `return lib.rw.open(${JSON.stringify(spec.locateTask)}, ${JSON.stringify(spec.repoDir)}, { top: 2, maxLines: 60 });`);
    record("S2", "Locate + open function", base, cm);
  }

  // S3: Blast radius (callers + impact)
  {
    const c1 = runSync(["ripwire", spec.repoDir, `--callers=${spec.symbol}`], ws);
    const c2 = runSync(["ripwire", spec.repoDir, `--impact=${spec.symbol}`], ws);
    const base = sumBaseline([
      { bytes: Buffer.byteLength(c1.stdout), ms: c1.ms, ok: c1.code === 0 },
      { bytes: Buffer.byteLength(c2.stdout), ms: c2.ms, ok: c2.code === 0 },
    ]);
    const cm = cmCall(ws, `return lib.rw.blast(${JSON.stringify(spec.symbol)}, ${JSON.stringify(spec.repoDir)});`);
    record("S3", "Blast radius (callers+impact)", base, cm);
  }

  // S4: Multi-file grep + inspect top 3 files
  {
    const rg = runSync(["rg", "-n", spec.grepQuery, spec.grepDir], ws);
    const hitFiles = Array.from(
      new Set(
        rg.stdout
          .split("\n")
          .map((l) => l.split(":")[0]!)
          .filter(Boolean)
      )
    ).slice(0, 3);
    const parts = [{ bytes: Buffer.byteLength(rg.stdout), ms: rg.ms, ok: rg.code <= 1 }];
    for (const f of hitFiles) {
      parts.push(readFileBytes(path.join(ws, f)));
    }
    const base = sumBaseline(parts);
    const cm = cmCall(
      ws,
      `return { summary: lib.grepSummary(${JSON.stringify(spec.grepDir)}, ${JSON.stringify(spec.grepQuery)}), ctx: lib.grepContext(${JSON.stringify(spec.grepDir)}, ${JSON.stringify(spec.grepQuery)}, { radius: 2, maxHits: 5 }) };`
    );
    record("S4", "Multi-file grep + inspect", base, cm);
  }

  // S5: Large Markdown spec lookup
  {
    const docAbs = path.join(ws, spec.markdownDoc);
    const base = sumBaseline([readFileBytes(docAbs)]);
    const cm = cmCall(
      ws,
      `return lib.sections(${JSON.stringify(spec.markdownDoc)}, new RegExp(${JSON.stringify(spec.markdownHeading)}, "i"), { maxSections: 2, maxLines: 60 });`
    );
    record("S5", "Markdown spec section read", base, cm);
  }

  // S6: Multi-repo git status + recent commit
  {
    const parts: Array<{ bytes: number; ms: number; ok: boolean }> = [];
    for (const d of spec.multiRepos) {
      const s = runSync(["git", "-C", d, "status", "-sb"], ws);
      const l = runSync(["git", "-C", d, "log", "-n", "1", "--oneline"], ws);
      parts.push({ bytes: Buffer.byteLength(s.stdout), ms: s.ms, ok: s.code === 0 });
      parts.push({ bytes: Buffer.byteLength(l.stdout), ms: l.ms, ok: l.code === 0 });
    }
    const base = sumBaseline(parts);
    const cm = cmCall(ws, `return lib.git.multiStatus(${JSON.stringify(spec.multiRepos)}, { log: 1 });`);
    record("S6", `Multi-repo git (${spec.multiRepos.length} repos)`, base, cm);
  }

  // S7: Multi-repo quality-delta gate
  {
    const parts: Array<{ bytes: number; ms: number; ok: boolean }> = [];
    for (const d of spec.multiRepos) {
      const q = runSync(["ripwire", d, "--quality-delta"], ws);
      parts.push({ bytes: Buffer.byteLength(q.stdout + q.stderr), ms: q.ms, ok: q.code === 0 || q.code === 2 });
    }
    const base = sumBaseline(parts);
    const cm = cmCall(ws, `return lib.rw.multiCheck(${JSON.stringify(spec.multiRepos)});`);
    record("S7", `Multi-repo quality gate (${spec.multiRepos.length})`, base, cm);
  }

  // S8: Mechanical multi-file replace preview (dry-run; baseline = rg -l + read matched files)
  {
    const rg = runSync(["rg", "-l", spec.replaceFrom, spec.grepDir], ws);
    const files = rg.stdout.split("\n").filter(Boolean).slice(0, 6);
    const parts = [{ bytes: Buffer.byteLength(rg.stdout), ms: rg.ms, ok: rg.code <= 1 }];
    for (const f of files) {
      parts.push(readFileBytes(path.join(ws, f)));
    }
    const base = sumBaseline(parts);
    const cm = cmCall(
      ws,
      `return lib.batchReplace(${JSON.stringify(spec.replaceGlob)}, ${JSON.stringify(spec.replaceFrom)}, ${JSON.stringify(spec.replaceTo)});`
    );
    record("S8", "Batch refactor dry-run", base, cm);
  }

  return results;
}

const { workspace, json } = parseArgs();
const spec = detectSpec(workspace);
const results = runSuite(spec);

const totBaseTok = results.reduce((a, r) => a + r.baseline.estTokens, 0);
const totCmTok = results.reduce((a, r) => a + r.codemode.estTokens, 0);
const totBaseCalls = results.reduce((a, r) => a + r.baseline.calls, 0);
const totCmCalls = results.reduce((a, r) => a + r.codemode.calls, 0);
const totBaseMs = results.reduce((a, r) => a + r.baseline.ms, 0);
const totCmMs = results.reduce((a, r) => a + r.codemode.ms, 0);
const overallPct = totBaseTok > 0 ? Math.round(((totBaseTok - totCmTok) / totBaseTok) * 1000) / 10 : 0;

// Compounding model: each saved turn avoids re-sending current context (e.g., 100k baseline ctx)
// AND each saved context token avoids being re-read on subsequent turns (avg 10 remaining turns).
const savedCalls = Math.max(0, totBaseCalls - totCmCalls);
const savedDirectTok = Math.max(0, totBaseTok - totCmTok);
const compoundedCacheReadsSaved = savedCalls * 100_000 + savedDirectTok * 10;

if (json) {
  console.log(
    JSON.stringify(
      {
        workspace,
        spec,
        totals: {
          baselineCalls: totBaseCalls,
          codemodeCalls: totCmCalls,
          baselineTokens: totBaseTok,
          codemodeTokens: totCmTok,
          directTokenSavingsPct: overallPct,
          baselineMs: totBaseMs,
          codemodeMs: totCmMs,
          estCompoundedInputTokensSavedAt100kCtx: compoundedCacheReadsSaved,
        },
        scenarios: results,
      },
      null,
      2
    )
  );
  process.exit(0);
}

console.log(`Workspace: ${workspace} (target: ${spec.repoDir}, multiRepos: ${spec.multiRepos.length})\n`);
console.log("ID\tSCENARIO\t\t\tCALLS\tBASE_TOK\tCM_TOK\tSAVED%\tBASE_MS\tCM_MS\tOK");
for (const r of results) {
  console.log(
    [
      r.id,
      r.name.padEnd(28),
      r.callReduction,
      r.baseline.estTokens,
      r.codemode.estTokens,
      `${r.tokenSavingsPct.toFixed(1)}%`,
      r.baseline.ms,
      r.codemode.ms,
      r.baseline.ok && r.codemode.ok ? "ok" : "WARN",
    ].join("\t")
  );
}

console.log("\n=== SUMMARY ===");
console.log(`Tool calls:    ${totBaseCalls} -> ${totCmCalls} (-${savedCalls} turns, -${Math.round((savedCalls / Math.max(1, totBaseCalls)) * 100)}%)`);
console.log(`Direct tokens: ${totBaseTok.toLocaleString()} -> ${totCmTok.toLocaleString()} (-${savedDirectTok.toLocaleString()} tok, -${overallPct.toFixed(1)}%)`);
console.log(`Latency:       ${totBaseMs}ms -> ${totCmMs}ms`);
console.log(`Compounded (at 100k ctx, 10 remaining turns): ~${Math.round(compoundedCacheReadsSaved / 1000).toLocaleString()}k fewer cumulative input/cache tokens`);
