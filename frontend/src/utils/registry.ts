const HUB = ['docker.io', 'index.docker.io', 'registry.hub.docker.com', 'registry-1.docker.io']

// The registry an image comes from, as the API names it (server/internal/registry Host). Docker Hub is what a name without a
// registry means.
export function registryHost(image: string): string {
  const [first, ...rest] = image.trim().split('/')
  if (!first) return ''
  const named = rest.length > 0 && (/[.:]/.test(first) || first === 'localhost')
  return !named || HUB.includes(first) ? 'docker.io' : first.toLowerCase()
}
