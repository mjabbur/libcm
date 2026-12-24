#!/usr/bin/env bun
/**
 * Real Antigravity Transcript A/B Comparator (Layer 2)
 *
 * Compares two real Antigravity CLI sessions (baseline vs full-codemode) directly
 * from ~/.gemini/antigravity-cli/brain/<id>/.system_generated/logs/transcript.jsonl.
 *
 * Usage:
 *   bun bench/compare-ab.ts <baseline_conv_id> <codemode_conv_id>
 */

import fs from "node:fs";
import os from "node:os";
import path from "node:path";

const brainDir = path.join(os.homedir(), ".gemini", "antigravity-cli", "brain");

interface SessionMetrics {
  id: string;
  turns: number;
  userInputs: number;
  startCtx: number;
  peakCtx: number;
  totalGrowth: number;
  avgDeltaPerTurn: number;
  sumInputTokens: number;
  sumCacheReadTokens: number;
  sumOutputTokens: number;
  cmRunCalls: number;
  cmErrors: number;
  rawRipwireCalls: number;
  readFileCalls: number;
  totalToolCalls: number;
  durationSec: number;
}

function resolveConvDir(prefix: string): string {
  const exact = path.join(brainDir, prefix);
  if (fs.existsSync(exact)) return prefix;
  const matches = fs.readdirSync(brainDir).filter((d) => d.startsWith(prefix));
  if (matches.length === 1) return matches[0]!;
  throw new Error(`Could not resolve unique conversation for '${prefix}' (matches=${matches.length})`);
}

function unquote(v: unknown): string {
  const s = String(v ?? "").trim();
  if (s.startsWith('"') && s.endsWith('"')) {
    try { return JSON.parse(s); } catch {}
  }
  return s;
}

function measure(prefix: string): SessionMetrics {
  const fullId = resolveConvDir(prefix);
  const tp = path.join(brainDir, fullId, ".system_generated", "logs", "transcript.jsonl");
  const lines = fs.readFileSync(tp, "utf8").split("\n").filter((l) => l.trim());
  const events = lines.map((l) => { try { return JSON.parse(l); } catch { return null; } }).filter(Boolean);

  let turns = 0, userInputs = 0, startCtx = 0, peakCtx = 0, prevCtx: number | null = null, totalGrowth = 0, posTurns = 0;
  let sumIn = 0, sumCache = 0, sumOut = 0;
  let cmRunCalls = 0, cmErrors = 0, rawRipwireCalls = 0, readFileCalls = 0, totalToolCalls = 0;
  let firstMs = Infinity, lastMs = 0;
  let awaitingCm = false;

  for (const ev of events) {
    if (ev.created_at) {
      const ms = Date.parse(ev.created_at);
      if (Number.isFinite(ms)) {
        if (ms < firstMs) firstMs = ms;
        if (ms > lastMs) lastMs = ms;
      }
    }
    if (ev.type === "USER_INPUT") userInputs++;

    const inp = ev.input_tokens ?? 0;
    const cache = ev.cache_read_tokens ?? 0;
    const out = ev.output_tokens ?? 0;
    const ctx = inp + cache;
    if (ctx > 0) {
      turns++;
      sumIn += inp;
      sumCache += cache;
      sumOut += out;
      if (!startCtx) startCtx = ctx;
      if (ctx > peakCtx) peakCtx = ctx;
      if (prevCtx !== null) {
        const d = ctx - prevCtx;
        if (d > 0 && d < 150_000) {
          totalGrowth += d;
          posTurns++;
        }
      }
      prevCtx = ctx;
    }

    if (awaitingCm && (ev.output || ev.content)) {
      const txt = String(ev.output ?? ev.content ?? "");
      if (txt.includes("Command exited with code") || txt.includes("=== Error ===")) {
        awaitingCm = false;
        if (/Command exited with code [1-9]/.test(txt) || txt.includes("=== Error ===")) cmErrors++;
      }
    }

    if (Array.isArray(ev.tool_calls)) {
      for (const tc of ev.tool_calls) {
        totalToolCalls++;
        const n = String(tc.name ?? "");
        if (n === "read_file" || n === "view_file") readFileCalls++;
        else if (n === "run_command") {
          const cmd = unquote(tc.args?.CommandLine);
          if (/^cm\s+run\b/.test(cmd)) {
            cmRunCalls++;
            awaitingCm = true;
          } else if (/\bripwire\b/.test(cmd)) {
            rawRipwireCalls++;
          }
        }
      }
    }
  }

  return {
    id: fullId.slice(0, 8),
    turns,
    userInputs,
    startCtx,
    peakCtx,
    totalGrowth,
    avgDeltaPerTurn: posTurns > 0 ? Math.round(totalGrowth / posTurns) : 0,
    sumInputTokens: sumIn,
    sumCacheReadTokens: sumCache,
    sumOutputTokens: sumOut,
    cmRunCalls,
    cmErrors,
    rawRipwireCalls,
    readFileCalls,
    totalToolCalls,
    durationSec: Number.isFinite(firstMs) && lastMs > firstMs ? Math.round((lastMs - firstMs) / 1000) : 0,
  };
}

if (process.argv.length < 4) {
  console.error("Usage: bun bench/compare-ab.ts <baseline_conv_id> <codemode_conv_id>");
  process.exit(2);
}

const base = measure(process.argv[2]!);
const cm = measure(process.argv[3]!);

function deltaPct(b: number, c: number): string {
  if (b === 0) return "-";
  const pct = ((c - b) / b) * 100;
  return `${pct > 0 ? "+" : ""}${pct.toFixed(1)}%`;
}

const rows: Array<[string, number, number]> = [
  ["Turns", base.turns, cm.turns],
  ["Total tool calls", base.totalToolCalls, cm.totalToolCalls],
  ["  cm run calls", base.cmRunCalls, cm.cmRunCalls],
  ["  cm run errors", base.cmErrors, cm.cmErrors],
  ["  raw ripwire calls", base.rawRipwireCalls, cm.rawRipwireCalls],
  ["  read_file calls", base.readFileCalls, cm.readFileCalls],
  ["Peak context (tok)", base.peakCtx, cm.peakCtx],
  ["Total ctx growth (tok)", base.totalGrowth, cm.totalGrowth],
  ["Avg growth / turn (tok)", base.avgDeltaPerTurn, cm.avgDeltaPerTurn],
  ["Cumulative uncached in", base.sumInputTokens, cm.sumInputTokens],
  ["Cumulative cache reads", base.sumCacheReadTokens, cm.sumCacheReadTokens],
  ["Cumulative output tok", base.sumOutputTokens, cm.sumOutputTokens],
  ["Wall duration (sec)", base.durationSec, cm.durationSec],
];

console.log(`A/B Comparison: Baseline (${base.id}) vs Full Codemode (${cm.id})\n`);
console.log("METRIC\t\t\t\tBASELINE\tCODEMODE\tDELTA");
for (const [label, b, c] of rows) {
  console.log(`${label.padEnd(28)}\t${b.toLocaleString().padStart(10)}\t${c.toLocaleString().padStart(10)}\t${deltaPct(b, c)}`);
}
