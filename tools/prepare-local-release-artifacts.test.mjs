import assert from "node:assert/strict";
import test from "node:test";

import {
  checksumText,
  identityText,
  isSafeArtifactPath,
  parseArguments,
} from "./prepare-local-release-artifacts.mjs";

const head = "a".repeat(40);
const releaseInput = "b".repeat(64);

test("release artifact arguments and manifests are deterministic", () => {
  const options = parseArguments([
    "--output-directory",
    "/tmp/output",
    "--expected-head",
    head,
    "--expected-release-input-sha256",
    releaseInput,
    "--npm-cache",
    "/tmp/npm",
    "--go-module-cache",
    "/tmp/go/pkg/mod",
    "--poppler-bundle",
    "/tmp/poppler",
  ]);
  assert.equal(options.expectedHead, head);
  assert.equal(
    identityText(options),
    `baseline_head=${head}\nrelease_input_sha256=${releaseInput}\nnode_version=v24.22.1\ngo_version=go1.26.10\ngo_image_id=sha256:a07f231c19b03e6106cf442f02a5bcf262147e744d15b7b5e4b6d81d420c70a0\nglibc_source_image_id=sha256:672c944cfd07599b5f1bb179869270cdc94c6254e41db4d431259693cb286b82\npoppler_version=26.05.0\npoppler_source_sha256=6fef27ff04f37db43054c86bcdff6128c9fb1f6af4ef3c8b369a7e9abd68d0bb\n`,
  );
  assert.equal(
    checksumText([
      ["web/index.html", "2".repeat(64)],
      ["server", "1".repeat(64)],
    ]),
    `${"1".repeat(64)}  server\n${"2".repeat(64)}  web/index.html\n`,
  );
  assert.throws(
    () => parseArguments(["--output-directory", "/tmp/output"]),
    /invalid_arguments/,
  );
  assert.equal(isSafeArtifactPath("poppler/lib/libstdc++.so.6"), true);
  assert.equal(
    isSafeArtifactPath("web/assets/_plugin-vue_export-helper-BDNMzG2s.js"),
    true,
  );
  assert.equal(isSafeArtifactPath("../outside"), false);
  assert.equal(isSafeArtifactPath("poppler/lib/name with space"), false);
  for (const path of [
    "/absolute",
    "web//empty",
    "web/./same",
    "web/../outside",
    "web/-option",
    "web/.hidden",
    "web/line\nbreak",
    "web/back\\slash",
  ]) {
    assert.equal(isSafeArtifactPath(path), false);
  }
});
