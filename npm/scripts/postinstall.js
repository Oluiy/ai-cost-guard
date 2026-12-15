#!/usr/bin/env node
"use strict";
// Downloads the fitguard binary for this machine from GitHub Releases,
// checks it against the published checksums like install.sh does, and
// unpacks it into dist/. No dependencies: Node's own https, and the
// system tar, which macOS, Linux and Windows 10+ all have (Windows'
// tar also opens .zip).

const fs = require("fs");
const path = require("path");
const http = require("http");
const https = require("https");
const crypto = require("crypto");
const { execFileSync } = require("child_process");

const { resolvePlatform, archiveName, binDir, binPath } = require("./platform");
const pkg = require("../package.json");

const REPO = "Oluiy/ai-cost-guard";
// The release tag is the package version with a "v" (1.2.3 -> v1.2.3).
// release.yml refuses to publish a tag that doesn't match.
const VERSION = process.env.FITGUARD_VERSION || `v${pkg.version}`;
const BASE_URL =
  process.env.FITGUARD_BASE_URL || `https://github.com/${REPO}/releases/download`;

function get(url, redirects) {
  redirects = redirects || 0;
  return new Promise((resolve, reject) => {
    if (redirects > 5) return reject(new Error(`too many redirects fetching ${url}`));
    // GitHub is always https, but tests point FITGUARD_BASE_URL at a
    // local http server.
    const transport = url.startsWith("http://") ? http : https;
    transport
      .get(url, { headers: { "User-Agent": "fitguard-npm-installer" } }, (res) => {
        if (res.statusCode >= 300 && res.statusCode < 400 && res.headers.location) {
          res.resume();
          return resolve(get(res.headers.location, redirects + 1));
        }
        if (res.statusCode !== 200) {
          res.resume();
          return reject(new Error(`GET ${url} -> HTTP ${res.statusCode}`));
        }
        const chunks = [];
        res.on("data", (c) => chunks.push(c));
        res.on("end", () => resolve(Buffer.concat(chunks)));
        res.on("error", reject);
      })
      .on("error", reject);
  });
}

function sha256(buf) {
  return crypto.createHash("sha256").update(buf).digest("hex");
}

async function main() {
  const { goos, goarch } = resolvePlatform();
  const archive = archiveName(goos, goarch);
  const archiveUrl = `${BASE_URL}/${VERSION}/${archive}`;
  const checksumsUrl = `${BASE_URL}/${VERSION}/checksums.txt`;

  console.log(`fitguard: downloading ${archive} (${VERSION})...`);
  const [archiveBuf, checksumsBuf] = await Promise.all([
    get(archiveUrl),
    get(checksumsUrl),
  ]);

  const line = checksumsBuf
    .toString("utf8")
    .split("\n")
    .find((l) => l.trim().endsWith(archive));
  if (!line) {
    throw new Error(`no checksum entry for ${archive} in checksums.txt`);
  }
  const expected = line.trim().split(/\s+/)[0];
  const actual = sha256(archiveBuf);
  if (expected !== actual) {
    throw new Error(
      `checksum mismatch for ${archive}: expected ${expected}, got ${actual}`
    );
  }

  const dist = binDir();
  fs.mkdirSync(dist, { recursive: true });
  const archivePath = path.join(dist, archive);
  fs.writeFileSync(archivePath, archiveBuf);

  console.log("fitguard: extracting...");
  // The tar on macOS and Windows 10+ also opens .zip, so one call covers
  // every platform.
  execFileSync("tar", ["-xf", archivePath, "-C", dist, "fitguard" + (goos === "windows" ? ".exe" : "")], {
    stdio: "inherit",
  });
  fs.unlinkSync(archivePath);

  if (goos !== "windows") {
    fs.chmodSync(binPath(), 0o755);
  }

  console.log(`fitguard: installed to ${binPath()}`);
}

main().catch((err) => {
  console.error(`fitguard: install failed: ${err.message}`);
  console.error(
    "You can install manually instead: https://github.com/Oluiy/ai-cost-guard#installation"
  );
  process.exit(1);
});
