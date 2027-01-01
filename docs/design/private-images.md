# Private images

Status: **proposed 2027-01-01, not built.** Chas approved the feature with [moving out of Kaisen](kaisen-moving-out.md), whose
step 3 makes people publish an image to leave. How it's stored (section 4) is open.

## 1. What people get

An app can run an image that only its owner can pull. In the app's settings, next to the image, you enter the user name and the
access token for that registry. From then on deploys, image checks, auto-update, rollbacks and the deploy hook work as they do for
public images.

It works with every registry that speaks the normal Docker protocol with a user name and a token: GHCR, Docker Hub, GitLab, Quay,
Harbor. Registries whose tokens expire after hours (Amazon ECR, Google Artifact Registry with a short-lived token) aren't
supported in the first version. Google's service account key works, because it's a fixed password.

## 2. Decisions

| Question | Decision | Why |
|---|---|---|
| One login per app or per project? | Per app | A project login would let every app in the project pull everything that token can read |
| What does a login belong to? | One app and one registry host | Otherwise a project member could point the image at their own registry and receive the token |
| What if the image moves to another host? | The login is removed in the same step, and the form says so | Same reason |
| Is it checked when saved? | Yes, by reading the app's image with it | A typo shows up now, not at the next node replacement |
| Is a login needed for public images? | No, and the page doesn't ask for one unless the image can't be read without it | Most apps don't need it |
| Who can set it? | Whoever can change the app's image | It's part of the same setting |

## 3. Security

- The token is stored encrypted like secret variables, and no answer, log line or audit entry contains it. The page shows the host,
  the user name and when it was saved.
- It's only sent over HTTPS, to the login's own host and to the token service that host names. It's dropped on a redirect to
  another host. The existing address rules (no private addresses) apply to all of these.
- Kubernetes gets it as a pull secret in the app's own namespace. Apps have no access to the cluster's API, so the app can't read it.
- **Images stay on a node after a pull**, and another app on that node could start one without a login. The image check prevents
  that: before PicoPaaS deploys an image, it reads it with that app's own login or with none. Someone without access is refused
  there.
- Error texts stay as vague as today, so nobody can use the form to find out which private images exist.
- The help text asks for a token that can only read packages (`read:packages` on GitHub).

## 4. Where it's stored

It needs a table: `app_registry_logins` (app, host, user name, encrypted token, saved at). It would be the first schema change
since Go took over, while Python is still the way back.

| | Go only | Both servers | Wait until Python is removed |
|---|---|---|---|
| Work | One server, one migration | About twice as much, and two migration tools that must agree | One server |
| If we go back to Python | It ignores the table. Apps with a private image keep running, but can't be moved to a new node or updated until Go is back | Everything works | Nothing to go wrong |
| When | Now | Now | Mid-January at the earliest |

**Recommendation: Go only.** A new table that Python never reads can't break it, and going back to Python is an emergency step that
we expect to drop in two weeks. Until then the routes stay out of the comparison of both servers and get Go tests instead.

## 5. How it's built

- `PUT /apps/{id}/registry-login` with `{username, token}`; `GET` returns `{host, username, saved_at}` or null; `DELETE` removes it.
  Creating an app and changing its image accept the same two fields, because a private image can't be checked without them.
- The registry client takes an optional login. It answers the registry's challenge with it: in the token request for most
  registries, or directly for those that use basic authentication.
- The reconciler writes a `kubernetes.io/dockerconfigjson` secret and names it in `imagePullSecrets` for the app, its scheduled
  jobs and one-off runs. Removing the login removes both.
- Auto-update that gets "no access" says so on the app's page: the token may have expired.
- Spec files and the CLI: the CLI reads the token from an environment variable or standard input, never from the spec file.
- The checklist for leaving Kaisen offers **Keep it private** in step 3.

## 6. Tests

A registry stand-in with both kinds of login: right, wrong and expired tokens; a changed host; redirects; a token service on another
host; no token in any answer, log or audit line. Then a private GHCR image on a throwaway app in production, with a restart on a
node that hasn't got the image, if there's a second node that day.
