#!/usr/bin/env node
// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const REQUIRED_LEGAL_FILES = [
  "LICENSE",
  "CLA.md",
  "ATTRIBUTION.md",
  "TRADEMARKS.md",
  "NOTICE",
];
const REQUIRED_PACKAGE_FILES = [
  "LICENSE",
  "ATTRIBUTION.md",
  "TRADEMARKS.md",
  "NOTICE",
];
const SOURCE_ROOTS = ["cmd", "internal", "npm/bin", "bin", "scripts"];
const SOURCE_EXTENSIONS = new Set([
  ".go",
  ".js",
  ".mjs",
  ".cjs",
  ".ts",
  ".tsx",
  ".sh",
  ".py",
]);

const errors = [];

for (const rel of REQUIRED_LEGAL_FILES) {
  if (!fs.existsSync(path.join(ROOT, rel))) {
    errors.push(`Missing required legal file: ${rel}`);
  }
}

const pkg = JSON.parse(fs.readFileSync(path.join(ROOT, "package.json"), "utf8"));
if (pkg.license !== "AGPL-3.0-only") {
  errors.push(`package.json license must be "AGPL-3.0-only" (got ${JSON.stringify(pkg.license)})`);
}
const pkgFiles = new Set(Array.isArray(pkg.files) ? pkg.files : []);
for (const rel of REQUIRED_PACKAGE_FILES) {
  if (!pkgFiles.has(rel)) {
    errors.push(`package.json files must include ${rel}`);
  }
}

const gitOutput = execFileSync(
  "git",
  ["ls-files", "--cached", "--others", "--exclude-standard", "--", ...SOURCE_ROOTS],
  { cwd: ROOT, encoding: "utf8" },
);
const sourceFiles = [
  ...new Set(
    gitOutput
      .split("\n")
      .map((line) => line.trim())
      .filter((rel) => rel && SOURCE_EXTENSIONS.has(path.extname(rel))),
  ),
].sort();

if (sourceFiles.length === 0) {
  errors.push(`No tracked source files found under ${SOURCE_ROOTS.join(", ")}`);
}

for (const rel of sourceFiles) {
  const full = path.join(ROOT, rel);
  if (!fs.existsSync(full)) {
    continue;
  }
  const head = fs.readFileSync(full, "utf8").split("\n").slice(0, 10).join("\n");
  if (!head.includes("SPDX-License-Identifier: AGPL-3.0-only")) {
    errors.push(`Missing AGPL-3.0-only SPDX header: ${rel}`);
  }
  if (!head.includes("ATTRIBUTION.md")) {
    errors.push(`Missing Section 7 ATTRIBUTION.md header: ${rel}`);
  }
}

if (errors.length > 0) {
  for (const err of errors) {
    console.error(`ERROR: ${err}`);
  }
  process.exit(1);
}

console.log(
  `Legal check passed: ${sourceFiles.length} source files verified (AGPL-3.0-only + ATTRIBUTION.md), ${REQUIRED_LEGAL_FILES.length} required legal files present.`,
);
