// Release version bump, run by `npm version` (see the preversion and version
// scripts in package.json).
//
//   node version-bump.mjs --check   preversion: fail unless CHANGES.md has
//                                   exactly one "## [unreleased]" section, so
//                                   nothing is bumped without release notes.
//   node version-bump.mjs           version: stamp manifest.json, versions.json
//                                   and the CHANGES.md section with the new
//                                   version (npm_package_version).
import { readFileSync, writeFileSync } from 'fs';

const UNRELEASED = /^## \[unreleased\][ \t]*$/gim;

function unreleasedCount(changes) {
	return (changes.match(UNRELEASED) ?? []).length;
}

const changes = readFileSync('CHANGES.md', 'utf8');
const found = unreleasedCount(changes);
if (found !== 1) {
	console.error(
		`version-bump: CHANGES.md must have exactly one "## [unreleased]" section with the release notes (found ${found}).`,
	);
	process.exit(1);
}
if (process.argv.includes('--check')) {
	process.exit(0);
}

const targetVersion = process.env.npm_package_version;
if (!targetVersion) {
	console.error('version-bump: npm_package_version is not set; run this through `npm version`.');
	process.exit(1);
}

// read minAppVersion from manifest.json and bump version to target version
const manifest = JSON.parse(readFileSync('manifest.json', 'utf8'));
const { minAppVersion } = manifest;
manifest.version = targetVersion;
writeFileSync('manifest.json', JSON.stringify(manifest, null, '\t') + '\n');

// update versions.json with target version and minAppVersion from manifest.json
// but only if the target version is not already in versions.json
const versions = JSON.parse(readFileSync('versions.json', 'utf8'));
if (!(targetVersion in versions)) {
	versions[targetVersion] = minAppVersion;
	writeFileSync('versions.json', JSON.stringify(versions, null, '\t') + '\n');
}

// turn the unreleased section into this release's section (Keep a Changelog
// style: "## [1.2.3] - YYYY-MM-DD", local date)
const now = new Date();
const pad = (n) => String(n).padStart(2, '0');
const date = `${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())}`;
writeFileSync('CHANGES.md', changes.replace(UNRELEASED, `## [${targetVersion}] - ${date}`));
