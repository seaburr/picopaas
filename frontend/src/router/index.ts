import { createRouter, createWebHistory, type RouteLocationNormalized } from 'vue-router'
import { apiWarm } from '../api/client'
import { useAuthStore } from '../stores/auth'
import { useProjectsStore } from '../stores/projects'
import { projectApps, projectKaisen, projectNewApp } from '../utils/paths'

const router = createRouter({
  history: createWebHistory('/'),
  scrollBehavior(to, _from, saved) {
    if (to.hash) return { el: to.hash, top: window.innerWidth < 768 ? 64 : 8 } // mobile: clear the sticky guide bar
    return saved || { top: 0 }
  },
  routes: [
    { path: '/guide', redirect: '/guide/start' },
    { path: '/guide/admin', component: () => import('../views/GuideView.vue'), meta: { title: 'Admin guide', requiresAuth: true, requiresAdmin: true } },
    { path: '/guide/:doc(start|user|api|cli|recipes)', component: () => import('../views/GuideView.vue'), meta: { title: 'Docs', requiresAuth: true } },
    { path: '/pending', component: () => import('../views/AccountStatusView.vue'), meta: { requiresAuth: true, title: 'Account status' } },
    { path: '/login', component: () => import('../views/LoginView.vue'), meta: { title: 'Log in' } },
    { path: '/register', component: () => import('../views/RegisterView.vue'), meta: { title: 'Request access' } },
    { path: '/', component: { render: () => null }, meta: { requiresAuth: true } }, // always redirected in beforeEach
    { path: '/account', component: () => import('../views/AccountView.vue'), meta: { requiresAuth: true, title: 'Account' } },
    // Project-scoped lists and forms: the project id in the path decides what they show (the guard below selects it).
    { path: '/projects/:pid(\\d+)/apps', component: () => import('../views/AppsListView.vue'), meta: { requiresAuth: true, title: 'Apps' }, props: true },
    { path: '/projects/:pid(\\d+)/apps/new', component: () => import('../views/AppFormView.vue'), meta: { requiresAuth: true, title: 'New app' }, props: true },
    // Old unscoped URLs (bookmarks, backend links, docs): redirected in the guard to the current project's page.
    { path: '/apps', component: { render: () => null }, meta: { requiresAuth: true, legacy: 'apps' } },
    { path: '/apps/new', component: { render: () => null }, meta: { requiresAuth: true, legacy: 'apps/new' } },
    {
      path: '/apps/:id(\\d+)',
      component: () => import('../views/AppDetailView.vue'),
      meta: { requiresAuth: true, title: 'App' },
      props: true,
    },
    {
      path: '/apps/:id/edit',
      component: () => import('../views/AppFormView.vue'),
      meta: { requiresAuth: true, title: 'App settings' },
      props: true,
    },
    { path: '/apps/:id(\\d+)/settings', redirect: (to) => `/apps/${to.params.id}/edit` },
    { path: '/apps/:id(\\d+)/own-image', component: () => import('../views/AppOwnImageView.vue'), meta: { requiresAuth: true, title: 'Your own image' }, props: true },
    { path: '/projects/:pid(\\d+)/kaisen', component: () => import('../views/KaisenHomeView.vue'), meta: { requiresAuth: true, title: 'Kaisen' }, props: true },
    { path: '/projects/:pid(\\d+)/kaisen/new', component: () => import('../views/KaisenNewView.vue'), meta: { requiresAuth: true, title: 'New build' }, props: true },
    { path: '/projects/:pid(\\d+)/kaisen/settings', component: () => import('../views/KaisenSettingsView.vue'), meta: { requiresAuth: true, title: 'Kaisen settings' }, props: true },
    { path: '/kaisen', component: { render: () => null }, meta: { requiresAuth: true, legacy: 'kaisen' } },
    { path: '/kaisen/new', component: { render: () => null }, meta: { requiresAuth: true, legacy: 'kaisen/new' } },
    { path: '/kaisen/settings', component: { render: () => null }, meta: { requiresAuth: true, legacy: 'kaisen/settings' } },
    { path: '/kaisen/:id(\\d+)', component: () => import('../views/KaisenBuildView.vue'), meta: { requiresAuth: true, title: 'Build' }, props: true },
    { path: '/projects', component: () => import('../views/ProjectsListView.vue'), meta: { requiresAuth: true, title: 'Projects' } },
    { path: '/projects/new', component: () => import('../views/ProjectView.vue'), meta: { requiresAuth: true, title: 'New project' } },
    { path: '/projects/:id(\\d+)', component: () => import('../views/ProjectView.vue'), meta: { requiresAuth: true, title: 'Project' }, props: true },
    { path: '/invite/:token', component: () => import('../views/InviteView.vue'), meta: { requiresAuth: true, title: 'Project invite' }, props: true },
    { path: '/templates', component: () => import('../views/TemplatesView.vue'), meta: { requiresAuth: true, title: 'Templates' } },
    { path: '/keys', redirect: '/account#api-keys' },
    { path: '/api-keys', redirect: '/account#api-keys' },
    {
      path: '/admin',
      component: () => import('../views/AdminView.vue'),
      meta: { requiresAuth: true, requiresAdmin: true, title: 'Admin' },
    },
    {
      path: '/admin/health',
      component: () => import('../views/HealthView.vue'),
      meta: { requiresAuth: true, requiresAdmin: true, title: 'Health' },
    },
    // Unknown paths (public, no auth): a 404 page instead of an empty shell.
    { path: '/:pathMatch(.*)*', name: 'notfound', component: () => import('../views/NotFoundView.vue'), meta: { title: 'Page not found' } },
  ],
})

// On a first load the page's own data does not depend on /bootstrap, so start it now and let the view take it over
// (apiWarm). Wrong guesses cost one request: an anonymous visit gets a 401 here, and the legacy /apps URL only has
// the stored project choice to go on.
function warmPageData(to: RouteLocationNormalized) {
  const p = to.params
  if (/^\/apps\/\d+$/.test(to.path)) apiWarm(`/apps/${p.id}`)
  else if (/^\/projects\/\d+\/apps$/.test(to.path)) apiWarm(`/apps?project_id=${p.pid}`)
  else if (to.meta.legacy === 'apps') {
    const stored = Number(localStorage.getItem('picopaas.project'))
    if (Number.isInteger(stored) && stored > 0) apiWarm(`/apps?project_id=${stored}`)
  } else if (/^\/projects\/\d+$/.test(to.path)) {
    apiWarm(`/projects/${p.id}`)
    apiWarm(`/projects/${p.id}/members`)
  }
}

router.beforeEach(async (to) => {
  const auth = useAuthStore()
  if (!auth.loaded) {
    try {
      warmPageData(to)
    } catch {
      // storage blocked: no head start, nothing else lost
    }
    await auth.load()
  }
  if (to.meta.requiresAuth && !auth.user) {
    return to.fullPath === '/' ? '/login' : { path: '/login', query: { next: to.fullPath } }
  }
  if (auth.user && auth.user.status !== 'active') {
    return to.path === '/pending' ? undefined : '/pending'
  }
  // Everyone lands on /apps, except an admin on a fresh platform (no DB servers yet) who lands on the setup checklist.
  const home = auth.user?.role === 'platform_admin' && auth.user.features?.databases === false ? '/admin' : '/apps'
  if (to.path === '/') return home
  if (to.path === '/pending') return home
  if ((to.path.startsWith('/kaisen') || /^\/projects\/\d+\/kaisen/.test(to.path)) && auth.user?.features?.kaisen !== true) return '/apps'
  if (to.meta.requiresAdmin && auth.user?.role !== 'platform_admin') return '/apps'
  if (auth.user && (to.meta.legacy || to.params.pid)) {
    const projects = useProjectsStore()
    if (!projects.loaded) await projects.load()
    if (to.meta.legacy) {
      // The one place the stored "last clicked" project is still a best guess: old URLs carry no project.
      const pid = projects.current?.id
      if (pid === undefined) return '/projects'
      const path = { apps: projectApps(pid), 'apps/new': projectNewApp(pid), kaisen: projectKaisen(pid), 'kaisen/new': projectKaisen(pid, '/new'), 'kaisen/settings': projectKaisen(pid, '/settings') }[to.meta.legacy as string]
      return { path: path ?? '/projects', query: to.query, hash: to.hash, replace: true }
    }
    const pid = Number(to.params.pid)
    if (!projects.projects.some((p) => p.id === pid)) await projects.load() // a project created or joined in another tab
    if (projects.projects.some((p) => p.id === pid)) projects.select(pid)
    else if (!projects.loadError) return { name: 'notfound', params: { pathMatch: to.path.slice(1).split('/') }, query: to.query, hash: to.hash }
  }
  if ((to.path === '/login' || to.path === '/register') && auth.user) return home
})

// Per-route document.title, e.g. "Apps · PicoPaaS". A view can override it by setting document.title itself after mount.
router.afterEach((to) => {
  const t = to.meta.title as string | undefined
  document.title = t ? `${t} · PicoPaaS` : 'PicoPaaS'
})

export default router
