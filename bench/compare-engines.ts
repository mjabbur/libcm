#!/usr/bin/env bun
/**
 * Engine Comparison Benchmark: --cm-a vs --cm-b
 *
 * Compares two `cm` binaries side-by-side across binary footprint, cold start,
 * peak RSS, pure JS/TS microbenchmarks (M0-M4), realistic agent workflows (S1-S8),
 * and runtime/CLI capabilities (E1-E3).
 *
 * Usage:
 *   bun bench/compare-engines.ts --cm-a <path> --cm-b <path> [--workspace <dir>] [--max-output <bytes>] [--json]
 */

import fs from "node:fs";
import path from "node:path";

interface CliOptions {
  cmA: string;
  cmB: string;
  workspace: string;
  maxOutput: string;
  json: boolean;
}

interface WorkspaceTarget {
  sliceFiles: [string, string, string];
  treeDir: string;
  openTask: string;
  blastSymbol: string;
  grepDir: string;
  grepQuery: string;
  markdownDoc: string;
  markdownPattern: string;
  replaceGlob: string;
  replaceFrom: string;
  replaceTo: string;
}

interface RunSample {
  ms: number;
  rssKiB: number;
  stdoutBytes: number;
  code: number;
  ok: boolean;
  stdoutSample: string;
  stderrSample: string;
}

interface BenchStats {
  runs: number;
  okCount: number;
  medianMs: number;
  p95Ms: number;
  minMs: number;
  medianRssKiB: number;
  stdoutBytes: number;
  sampleErr?: string;
}

interface CaseDef {
  id: string;
  group: "micro" | "workflow" | "capability";
  name: string;
  args: string[];
  warmup: number;
  iters: number;
}

function printUsage(stream: "stdout" | "stderr" = "stderr"): void {
  const msg = [
    "Usage:",
    "  bun bench/compare-engines.ts --cm-a <path> --cm-b <path> [--workspace <dir>] [--max-output <bytes>] [--json]",
    "",
    "Options:",
    "  --cm-a <path>         Path to baseline cm binary (e.g., Rust 0.3.0)",
    "  --cm-b <path>         Path to candidate cm binary (e.g., Go libcm)",
    "  --workspace <dir>     Target workspace directory (default: current directory)",
    "  --max-output <bytes>  Value passed to --max-output for benchmark runs (default: 12288)",
    "  --json                Emit machine-readable JSON to stdout",
    "  -h, --help            Show this help message",
  ].join("\n");
  if (stream === "stdout") console.log(msg);
  else console.error(msg);
}

function parseArgs(argv: string[]): CliOptions {
  let cmA = "";
  let cmB = "";
  let workspace = process.cwd();
  let maxOutput = "12288";
  let json = false;

  const takeValue = (i: number, flag: string): string => {
    const val = argv[i + 1];
    if (!val || val.startsWith("-")) {
      console.error(`Missing value for ${flag}`);
      printUsage("stderr");
      process.exit(2);
    }
    return val;
  };

  for (let i = 0; i < argv.length; i++) {
    const a = argv[i]!;
    if (a === "-h" || a === "--help") {
      printUsage("stdout");
      process.exit(0);
    } else if (a === "--json") {
      json = true;
    } else if (a === "--cm-a") {
      cmA = path.resolve(takeValue(i++, a));
    } else if (a.startsWith("--cm-a=")) {
      cmA = path.resolve(a.slice("--cm-a=".length));
    } else if (a === "--cm-b") {
      cmB = path.resolve(takeValue(i++, a));
    } else if (a.startsWith("--cm-b=")) {
      cmB = path.resolve(a.slice("--cm-b=".length));
    } else if (a === "--workspace") {
      workspace = path.resolve(takeValue(i++, a));
    } else if (a.startsWith("--workspace=")) {
      workspace = path.resolve(a.slice("--workspace=".length));
    } else if (a === "--max-output") {
      maxOutput = takeValue(i++, a);
    } else if (a.startsWith("--max-output=")) {
      maxOutput = a.slice("--max-output=".length);
    } else {
      console.error(`Unknown argument: ${a}`);
      printUsage("stderr");
      process.exit(2);
    }
  }

  if (!cmA || !cmB) {
    console.error("Both --cm-a and --cm-b are required.");
    printUsage("stderr");
    process.exit(2);
  }
  const maxOutNum = Number(maxOutput);
  if (!Number.isInteger(maxOutNum) || maxOutNum < 512 || maxOutNum > 1048576) {
    console.error(`Invalid --max-output value: ${maxOutput} (expected integer 512..1048576)`);
    process.exit(2);
  }
  for (const [label, binPath] of [["--cm-a", cmA], ["--cm-b", cmB]] as const) {
    if (!fs.existsSync(binPath)) {
      console.error(`${label} binary not found: ${binPath}`);
      process.exit(2);
    }
  }
  if (!fs.existsSync(workspace) || !fs.statSync(workspace).isDirectory()) {
    console.error(`Workspace directory not found: ${workspace}`);
    process.exit(2);
  }

  return { cmA, cmB, workspace, maxOutput, json };
}

function detectTarget(workspace: string): WorkspaceTarget {
  if (fs.existsSync(path.join(workspace, "Cargo.toml")) && fs.existsSync(path.join(workspace, "src", "main.rs"))) {
    return {
      sliceFiles: ["Cargo.toml", "README.md", "src/main.rs"],
      treeDir: "src",
      openTask: "create_git_tools",
      blastSymbol: "create_git_tools",
      grepDir: "src",
      grepQuery: "PathPolicy",
      markdownDoc: "README.md",
      markdownPattern: "Highlights|CLI Usage",
      replaceGlob: "src/**/*.rs",
      replaceFrom: "CodemodeTool",
      replaceTo: "CodemodeToolV2",
    };
  }
  if (fs.existsSync(path.join(workspace, "go.mod")) && fs.existsSync(path.join(workspace, "internal", "cmcli", "cli.go"))) {
    return {
      sliceFiles: ["go.mod", "README.md", "internal/cmcli/cli.go"],
      treeDir: "internal",
      openTask: "ParseRunArgs",
      blastSymbol: "ParseRunArgs",
      grepDir: "internal",
      grepQuery: "RunArgs",
      markdownDoc: "README.md",
      markdownPattern: "Highlights|CLI Usage",
      replaceGlob: "internal/**/*.go",
      replaceFrom: "RunArgs",
      replaceTo: "RunArgsV2",
    };
  }
  const md = ["README.md", "AGENTS.md"].find((f) => fs.existsSync(path.join(workspace, f))) ?? "README.md";
  const candidateFiles = fs
    .readdirSync(workspace, { withFileTypes: true })
    .filter((d) => d.isFile() && !d.name.startsWith("."))
    .map((d) => d.name)
    .slice(0, 3);
  while (candidateFiles.length < 3) {
    candidateFiles.push(md);
  }
  return {
    sliceFiles: [candidateFiles[0]!, candidateFiles[1]!, candidateFiles[2]!],
    treeDir: ".",
    openTask: "main",
    blastSymbol: "main",
    grepDir: ".",
    grepQuery: "return",
    markdownDoc: md,
    markdownPattern: ".*",
    replaceGlob: "**/*",
    replaceFrom: "TODO",
    replaceTo: "DONE",
  };
}

const HAS_GNU_TIME = fs.existsSync("/usr/bin/time");

function runSample(bin: string, args: string[], cwd: string): RunSample {
  const cmd = HAS_GNU_TIME ? ["/usr/bin/time", "-v", bin, ...args] : [bin, ...args];
  const t0 = Bun.nanoseconds();
  const proc = Bun.spawnSync(cmd, { cwd, stdout: "pipe", stderr: "pipe" });
  const ms = (Bun.nanoseconds() - t0) / 1e6;

  const stdout = new TextDecoder().decode(proc.stdout);
  const stderr = new TextDecoder().decode(proc.stderr);

  let rssKiB = 0;
  let cmdStderr = stderr.trim();
  if (HAS_GNU_TIME) {
    const rssMatch = stderr.match(/Maximum resident set size \(kbytes\):\s*(\d+)/);
    rssKiB = rssMatch ? Number(rssMatch[1]) : 0;
    const errIdx = stderr.indexOf("\tCommand being timed:");
    cmdStderr = (errIdx >= 0 ? stderr.slice(0, errIdx) : stderr).trim();
  }

  const ok = proc.exitCode === 0 && !stdout.includes("=== Error ===");
  return {
    ms,
    rssKiB,
    stdoutBytes: Buffer.byteLength(stdout, "utf8"),
    code: proc.exitCode,
    ok,
    stdoutSample: stdout.trim().slice(0, 120),
    stderrSample: cmdStderr.slice(0, 120),
  };
}

function percentile(sorted: number[], p: number): number {
  if (sorted.length === 0) return 0;
  const idx = Math.min(sorted.length - 1, Math.floor((p / 100) * sorted.length));
  return sorted[idx]!;
}

function median(vals: number[]): number {
  const s = [...vals].sort((a, b) => a - b);
  const mid = Math.floor(s.length / 2);
  return s.length % 2 === 0 ? (s[mid - 1]! + s[mid]!) / 2 : s[mid]!;
}

function benchCase(bin: string, c: CaseDef, workspace: string): BenchStats {
  for (let i = 0; i < c.warmup; i++) {
    runSample(bin, c.args, workspace);
  }
  const samples: RunSample[] = [];
  for (let i = 0; i < c.iters; i++) {
    samples.push(runSample(bin, c.args, workspace));
  }
  const times = samples.map((s) => s.ms).sort((a, b) => a - b);
  const rss = samples.map((s) => s.rssKiB);
  const okCount = samples.filter((s) => s.ok).length;
  const firstFail = samples.find((s) => !s.ok);
  return {
    runs: c.iters,
    okCount,
    medianMs: Math.round(median(times) * 100) / 100,
    p95Ms: Math.round(percentile(times, 95) * 100) / 100,
    minMs: Math.round((times[0] ?? 0) * 100) / 100,
    medianRssKiB: Math.round(median(rss)),
    stdoutBytes: samples[0]?.stdoutBytes ?? 0,
    sampleErr: firstFail
      ? `exit=${firstFail.code} ${(firstFail.stderrSample || firstFail.stdoutSample).replace(/\s+/g, " ").slice(0, 90)}`
      : undefined,
  };
}

function buildCases(workspace: string, maxOutput: string, t: WorkspaceTarget): CaseDef[] {
  const commonFlags = ["run", "--workspace", workspace, "--max-output", maxOutput];
  const sliceSpecs = [
    { path: t.sliceFiles[0], start: 1, end: 25 },
    { path: t.sliceFiles[1], start: 1, end: 25 },
    { path: t.sliceFiles[2], start: 1, end: 40 },
  ];

  return [
    {
      id: "M0",
      group: "micro",
      name: "Cold start (return 1+1)",
      args: [...commonFlags, "return 1 + 1;"],
      warmup: 3,
      iters: 15,
    },
    {
      id: "M1",
      group: "micro",
      name: "CPU loop (100k int ops)",
      args: [
        ...commonFlags,
        "let s = 0; for (let i = 0; i < 100000; i++) s += (i * 3) ^ (i >>> 1); return s;",
      ],
      warmup: 2,
      iters: 10,
    },
    {
      id: "M2",
      group: "micro",
      name: "JSON stringify+parse (1k objs)",
      args: [
        ...commonFlags,
        'const arr = Array.from({length: 1000}, (_, i) => ({ id: i, name: "item_" + i, tags: ["a", "b", "c"], active: i % 2 === 0 })); const s = JSON.stringify(arr); const parsed = JSON.parse(s); return { len: parsed.length, bytes: s.length, last: parsed[999].name };',
      ],
      warmup: 2,
      iters: 10,
    },
    {
      id: "M3",
      group: "micro",
      name: "RegExp match (500 lines)",
      args: [
        ...commonFlags,
        'const txt = "alpha=123 beta=456 gamma=789\\n".repeat(500); const hits = txt.match(/[a-z]+=[0-9]+/g); return hits ? hits.length : 0;',
      ],
      warmup: 2,
      iters: 10,
    },
    {
      id: "M4",
      group: "micro",
      name: "FS lib.tree + lib.slices (3 files)",
      args: [
        ...commonFlags,
        `return { tree: lib.tree(${JSON.stringify(t.treeDir)}, 2), slices: lib.slices(${JSON.stringify(sliceSpecs)}) };`,
      ],
      warmup: 2,
      iters: 10,
    },
    {
      id: "S1",
      group: "workflow",
      name: "Repo orientation (lib.rw.orient)",
      args: [...commonFlags, 'return lib.rw.orient(".");'],
      warmup: 1,
      iters: 7,
    },
    {
      id: "S2",
      group: "workflow",
      name: "Locate + open (lib.rw.open)",
      args: [...commonFlags, `return lib.rw.open(${JSON.stringify(t.openTask)}, ".", { top: 2, maxLines: 60 });`],
      warmup: 1,
      iters: 7,
    },
    {
      id: "S3",
      group: "workflow",
      name: "Blast radius (lib.rw.blast)",
      args: [...commonFlags, `return lib.rw.blast(${JSON.stringify(t.blastSymbol)}, ".");`],
      warmup: 1,
      iters: 7,
    },
    {
      id: "S4",
      group: "workflow",
      name: "Multi-file grep+ctx (lib.grep*)",
      args: [
        ...commonFlags,
        `return { summary: lib.grepSummary(${JSON.stringify(t.grepDir)}, ${JSON.stringify(t.grepQuery)}), ctx: lib.grepContext(${JSON.stringify(t.grepDir)}, ${JSON.stringify(t.grepQuery)}, { radius: 2, maxHits: 5 }) };`,
      ],
      warmup: 1,
      iters: 10,
    },
    {
      id: "S5",
      group: "workflow",
      name: "Markdown sections (lib.sections)",
      args: [
        ...commonFlags,
        `return lib.sections(${JSON.stringify(t.markdownDoc)}, new RegExp(${JSON.stringify(t.markdownPattern)}, "i"), { maxSections: 2, maxLines: 60 });`,
      ],
      warmup: 2,
      iters: 10,
    },
    {
      id: "S6",
      group: "workflow",
      name: "Git status+log (lib.git.multiStatus)",
      args: [...commonFlags, 'return lib.git.multiStatus(["."], { log: 1 });'],
      warmup: 1,
      iters: 7,
    },
    {
      id: "S7",
      group: "workflow",
      name: "Quality gate (lib.rw.multiCheck)",
      args: [...commonFlags, 'return lib.rw.multiCheck(["."]);'],
      warmup: 1,
      iters: 5,
    },
    {
      id: "S8",
      group: "workflow",
      name: "Batch replace dry-run (lib.batchReplace)",
      args: [
        ...commonFlags,
        `return lib.batchReplace(${JSON.stringify(t.replaceGlob)}, ${JSON.stringify(t.replaceFrom)}, ${JSON.stringify(t.replaceTo)});`,
      ],
      warmup: 1,
      iters: 7,
    },
    {
      id: "E1",
      group: "capability",
      name: "Native TypeScript (type erasure)",
      args: [
        ...commonFlags,
        'interface Item { id: number; name: string } const xs: Item[] = [{ id: 1, name: "ok" }]; return xs.map((x: Item): string => x.name);',
      ],
      warmup: 0,
      iters: 1,
    },
    {
      id: "E2",
      group: "capability",
      name: "Strict unknown flag rejection",
      args: ["run", "--workspace", workspace, "--bogus-flag", "return 1;"],
      warmup: 0,
      iters: 1,
    },
    {
      id: "E3",
      group: "capability",
      name: "Large --max-output (64 KiB)",
      args: ["run", "--workspace", workspace, "--max-output", "65536", 'return "x".repeat(40000);'],
      warmup: 0,
      iters: 1,
    },
  ];
}

function main(): void {
  const opts = parseArgs(process.argv.slice(2));
  const target = detectTarget(opts.workspace);
  const cases = buildCases(opts.workspace, opts.maxOutput, target);

  const statA = fs.statSync(opts.cmA);
  const statB = fs.statSync(opts.cmB);
  const verA = new TextDecoder().decode(Bun.spawnSync([opts.cmA, "--version"]).stdout).trim();
  const verB = new TextDecoder().decode(Bun.spawnSync([opts.cmB, "--version"]).stdout).trim();

  const rows = cases.map((c) => {
    const a = benchCase(opts.cmA, c, opts.workspace);
    const b = benchCase(opts.cmB, c, opts.workspace);
    const speedup = a.medianMs > 0 && b.medianMs > 0 ? Math.round((a.medianMs / b.medianMs) * 100) / 100 : 0;
    return { id: c.id, group: c.group, name: c.name, cmA: a, cmB: b, speedup };
  });

  const payload = {
    meta: {
      cmA: { bin: opts.cmA, version: verA, sizeBytes: statA.size },
      cmB: { bin: opts.cmB, version: verB, sizeBytes: statB.size },
      workspace: opts.workspace,
      maxOutput: Number(opts.maxOutput),
      gnuTimeRss: HAS_GNU_TIME,
    },
    results: rows,
  };

  if (opts.json) {
    console.log(JSON.stringify(payload, null, 2));
    return;
  }

  console.log(`cm-a: ${verA} (${(statA.size / 1024 / 1024).toFixed(2)} MiB)`);
  console.log(`cm-b: ${verB} (${(statB.size / 1024 / 1024).toFixed(2)} MiB)`);
  console.log(`workspace: ${opts.workspace} | max-output: ${opts.maxOutput} B\n`);
  console.log("ID\tNAME\t\t\t\t\tA_MS\tB_MS\tRATIO\tA_RSS\tB_RSS\tA_B\tB_B\tOK(A/B)");
  for (const r of rows) {
    const ratio = r.group === "capability" ? "-" : `${r.speedup.toFixed(2)}x`;
    console.log(
      [
        r.id,
        r.name.padEnd(38),
        r.cmA.medianMs.toFixed(1),
        r.cmB.medianMs.toFixed(1),
        ratio,
        `${(r.cmA.medianRssKiB / 1024).toFixed(1)}M`,
        `${(r.cmB.medianRssKiB / 1024).toFixed(1)}M`,
        r.cmA.stdoutBytes,
        r.cmB.stdoutBytes,
        `${r.cmA.okCount}/${r.cmA.runs} | ${r.cmB.okCount}/${r.cmB.runs}`,
      ].join("\t")
    );
    if (r.cmA.sampleErr || r.cmB.sampleErr) {
      console.log(`   ↳ notes: cm-a=${r.cmA.sampleErr ?? "ok"} | cm-b=${r.cmB.sampleErr ?? "ok"}`);
    }
  }
}

main();
