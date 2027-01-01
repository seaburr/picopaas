# Moving an app out of Kaisen

Status: **built 2027-01-01** (approved by Chas the same day). Chas's idea: once the code is changed outside Kaisen, the app leaves Kaisen and
becomes a regular app that keeps its database and storage, and its owner is asked to switch to an image they build.

## 1. What people get

Someone starts an app in Kaisen, outgrows it, and goes on with Claude Code, another tool or by hand. That's a good outcome, so
leaving should cost them nothing: the app keeps running at the same address with the same data, and the page tells them the
next step.

Today Kaisen doesn't notice. Its next push replaces the branch's files with its own copy, and the outside work is gone from
the branch's newest version.

## 2. Decisions

| Question | Decision | Why |
|---|---|---|
| When does an app leave? | As soon as Kaisen sees a commit that isn't its own on the branch it pushes to. Also by hand, with **Move out of Kaisen**, at any time | Builds that are only downloaded have no repository to look at, so they need the button |
| Automatic, or ask first? | Automatic. Nothing about the running app changes at that moment, and it can be undone | Asking first leaves a half-state where Kaisen is locked and the app belongs to nobody |
| Can it come back? | Yes, with **Return to Kaisen**, until the app first runs on its own image | A bot's commit or a typo fixed on GitHub shouldn't end a build for good |
| Does Kaisen ever merge outside changes? | No | It would need to read and understand someone else's changes, at the user's cost, with no safe answer to a conflict |
| Must they switch to their own image? | No. They're asked to, with no deadline | The app works as it is. It just can't get new code any other way |

## 3. What happens to each part

| Part | On moving out | On switching to their own image |
|---|---|---|
| Address, custom domain, logs, backups, limits | Unchanged | Unchanged |
| Database, bucket, volume | Unchanged: they already belong to the app, not to the build | Unchanged. The same `DB_*`, `DATABASE_URL` and `S3_*` variables reach the new image |
| Build secrets | Unchanged: the app already has its own copy. They're edited in the app's Settings from now on | Unchanged |
| Running code | Kaisen's last version, on Kaisen's runtime image. No restart | Their image |
| Scheduled jobs | Become the app's own, so they can be edited | Same commands, run in the new image. The checklist lists them |
| Accounts (app foundation) | Unchanged | The platform's test account is switched off |
| Browser error reports | Stop | Gone |
| The build in Kaisen | Read-only: files, download, history, **Fork**, **Return to Kaisen**. No runs, pushes or deploys | The same, without **Return to Kaisen** |

One thing has to be fixed first. A Kaisen app downloads its code from the platform each time it starts. Deleting a build
deletes that code, even when the person chose to keep the app, so a kept app fails at its next restart. No live app is in this
state today (checked 2027-01-01: all four Kaisen apps still have their build). The rule becomes: **the code an app starts from
is kept until that app is deleted.** That also keeps rolling back to Kaisen's version possible after a switch.

## 4. When Kaisen looks

- before a run starts, so nobody pays for a run that can't be pushed;
- before every push, including the automatic one after a run;
- when someone opens the build page, in the background, at most once every 10 minutes per build.

There's no check on a timer. An app whose owner never comes back to Kaisen runs on as before, and nothing can overwrite their
code without one of the checks above.

"Not its own" means the newest commit lacks the mark Kaisen puts in its commit messages, or its content doesn't match the mark.
After a `kaisen/...` branch was merged and deleted, the default branch is compared instead. When GitHub doesn't answer, nothing
moves: the run goes ahead and the push checks again.

Not noticed: downloaded code, other branches, and squash merges whose message drops Kaisen's. **Move out of Kaisen** is for those.

## 5. What people see

**On the app page**, until the switch is done:

> **This app has moved out of Kaisen**
> Its code was changed on GitHub (view the change), so Kaisen no longer updates it. The app still runs Kaisen's last version,
> with the same database and storage. To run your own version, switch to an image you build.
>
> Switch to your own image · Return to Kaisen

The app's notification channels get the event `moved_out`, because the person who pushed may not be looking at PicoPaaS.

**Switch to your own image** opens a checklist, filled in for this app:

1. **Check the Dockerfile.** Kaisen writes one, but previews don't use it, so it has never been built. Build it once locally.
2. **Add the workflow.** A ready GitHub Actions file that builds the image, pushes it to GHCR and calls the deploy hook.
   Kaisen can't add it itself: its GitHub token may not write workflows.
3. **Let PicoPaaS pull the image.** GitHub makes new packages private. They can stay that way: the next step takes a token with the image
   ([private images](private-images.md)). Or make the package public; the page says plainly that anyone can then download the code.
4. **Enter the image.** The usual checks run (readable, not root, size limit). If the new version doesn't start, PicoPaaS goes
   back to Kaisen's version by itself.
5. **Afterwards:** turn on the health check (the path from `kaisen.json` is filled in) and create the deploy hook, so later
   pushes deploy on their own.

The health check stays off until step 5 on purpose. Kaisen's runtime installs packages at start, and a check that's tuned for
a built image could fail it during a rollback.

**On the build page** the message box is replaced by one line with a link to the app.

**Return to Kaisen** says what it does first: Kaisen goes on from its own copy, without the outside changes. If they're still
on the branch, its next push goes to a new one and leaves theirs alone. Returning itself pushes nothing.

**A build that was never deployed** has no app to move. It becomes read-only too, and the page offers **Create an app from your
image** instead.

## 6. How it's built

- No database change, so both servers stay in step while Python is the fallback. The build gets the status `moved` and keeps
  `app_id`; the app loses `kaisen_build_id`. Every place that treats an app as Kaisen's already needs both, so deploys stop by
  themselves. The app page finds its former build through `app_id`.
- `POST /kaisen/builds/{id}/move-out` and `POST /kaisen/builds/{id}/return`: anyone who can run the build; both audited. An
  automatic move is recorded as the platform's, with the commit.
- A run, push or deploy on a moved build answers 409.
- Changing the image of a moved app away from Kaisen's runtime removes the test account's password and the error-report token
  from its variables. `KAISEN_BUNDLE_URL` and its checksum stay for rollbacks.
- **Return** is refused once the app's version history holds an image that isn't Kaisen's runtime.
- A moved build still counts toward the project's build limit. Deleting it frees the place and no longer harms the app.

## 7. Order

1. Keep the code of an app whose build is deleted (a fix that stands on its own).
2. Move out and return, by hand and automatic, with the two pages and the notification.
3. The checklist with the workflow file, tried end to end on a throwaway app with a database: build in Kaisen, edit on GitHub,
   move, switch image, check the data, roll back.

## 8. Open

- **Private images.** Step 3 of the checklist is the weak spot: someone with a private repository has to publish their code to
  leave Kaisen fully. Pulling private images needs a registry login per app. It helps every PicoPaaS user, so it should be its
  own piece of work, right after this one. Until then those apps can stay on Kaisen's last version.
