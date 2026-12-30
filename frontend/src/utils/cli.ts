// The CLI that belongs to this version of the platform: __VERSION__ is what scripts/version.sh says for this commit, and
// .github/workflows/release.yml publishes the files under the same version. cli-go/release.sh names them.
export const version = __VERSION__
const base = `https://github.com/seaburr/picopaas/releases/download/v${version}`

export const downloads = [
  { system: 'macOS (Apple silicon)', file: 'picopaas-macos-arm64' },
  { system: 'macOS (Intel)', file: 'picopaas-macos-amd64' },
  { system: 'Linux (x86-64)', file: 'picopaas-linux-amd64' },
  { system: 'Linux (ARM64)', file: 'picopaas-linux-arm64' },
  { system: 'Windows (x86-64)', file: 'picopaas-windows-amd64.exe' },
].map((d) => ({ ...d, url: `${base}/${d.file}` }))
export const checksums = `${base}/SHA256SUMS`
