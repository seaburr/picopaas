# iOS and Android apps from Kaisen (research, 2026-12-02)

Author role: manager. Desk research only: nothing built or measured. Prices come from vendor pages and search results
on 2026-12-02 and some figures disagree between sources (marked "check"); confirm on the vendor page before a request.

## The constraint

Kaisen today writes files, deploys a preview as an ordinary PicoPaaS app (runtime image: node 22 + python 3, 384 MB
RAM, Linux), and can push the files to a GitHub repo (`app/kaisen/pushing.py`). Mobile apps break three of those
assumptions:

1. **iOS binaries need macOS + Xcode.** Nothing on DOKS can produce an `.ipa`. Some Mac has to do it (cloud CI or a
   build service).
2. **Android builds run on Linux but are heavy.** Gradle + the Android SDK want several GB of RAM and a multi-GB image;
   far outside the 384 MB / 512 MB app caps. Not a preview-pod job.
3. **Store distribution needs the user's own accounts and signing keys.** Apple Developer Program ($99/yr), Google Play
   ($25 once). PicoPaaS must never hold a shared signing identity; credentials stay the user's.

So the question is not "can Kaisen compile it" but "what does Kaisen write, how is it previewed, and whose Mac builds it".

## Options

### A. PWA (installable web app) — works today, $0

Kaisen already builds static/node web apps. Add a manifest, service worker and icons and it installs to the home
screen on Android and iOS. iOS supports web push for home-screen apps since 16.4 (needs install + a user gesture;
reliability reports are mixed, and EU behaviour has had exceptions — check). No store listing, no native APIs beyond
the web platform.

Work: a builder-prompt section + a "mobile/PWA" starter, maybe a reviewer check for manifest/icons. Small.

### B. Expo (React Native) project, previewed on the web and on device — recommended

Kaisen writes an Expo app. Three tiers, each usable alone:

1. **Browser preview on PicoPaaS (free).** `expo export --platform web` produces a static site (react-native-web).
   The runtime installs deps and builds it; the preview is an ordinary static app. Gives the agent the same
   deploy/test/log loop it has now. Caveat: web rendering is close to, not identical to, native; native-only modules
   need web fallbacks. Need to measure whether `npm install` + the web export fit the runtime's memory and boot time.
2. **On-device preview via Expo Go / EAS Update (free tier).** Publishing the JS bundle with EAS Update lets the user
   open it on their phone in Expo Go (or a dev client) from a QR code, no store build. Free plan covers 1,000 monthly
   active users for updates. Needs the user's Expo access token as a build secret.
3. **Store builds via EAS Build (free tier, user's account).** Expo's cloud builds iOS and Android on their Macs.
   Free plan is a limited monthly count of low-priority builds (sources say about 15 iOS + 15 Android, or 30 total with
   15 iOS — check), 45-minute timeout; Starter $19/mo with $45 build credit. EAS can manage signing credentials and
   submit to TestFlight / Play internal testing.

Where `eas` runs: **not in the Kaisen worker** (it holds platform secrets and has no business running user tooling).
Two clean choices:
- **GitHub route (preferred first):** Kaisen already pushes to the user's repo. Generate a GitHub Actions workflow
  (`eas build --non-interactive`, `eas update`) that uses the user's `EXPO_TOKEN` repo secret. PicoPaaS never sees the
  token or the signing keys; the build cost is the user's Expo plan and the workflow runs on an ubuntu runner (EAS does
  the macOS part). Zero platform change beyond prompts/starter.
- **Job pod route (later):** a one-off pod in the build's namespace runs `eas update` with the token as an app secret,
  so Kaisen can post the QR code in the run summary. More integrated, needs a new job type and a security review.

### C. Capacitor (web app in a native shell)

Wraps the web app Kaisen already makes; native plugins for camera, push, etc. Preview is just the web app. But the
native build still needs Xcode/Gradle (no hosted equivalent as turnkey as EAS; Ionic Appflow is paid), so builds would
go through generic CI (below). Good fit if most generated apps stay web-first; weaker on-device dev loop than Expo Go.

### D. Generic Mac CI (Flutter, native Swift/Kotlin, Capacitor)

- **Codemagic:** 500 free macOS M2 minutes/month on a personal account (not teams), then pay as you go (~$0.095/min per
  one third-party listing — check).
- **GitHub Actions macOS runners:** free on public repos; private repos billed per minute (GitHub docs list $0.062/min
  for standard macOS — check, pricing changed January 2026).

Both work from the repo Kaisen pushes. Flutter/native Swift give the agent no browser preview at all (Flutter web
exists but drifts further from native), and the agent can't run Xcode itself, so its build-test loop is blind. Not
recommended as Kaisen's first mobile target.

## Recommendation

1. **Now, small:** PWA guidance + starter (A). Ships the "use it on my phone" case with no new infra or cost.
2. **Next:** Expo starter (B1 + B3 via GitHub route). Kaisen writes an Expo app, previews it as a web export on
   PicoPaaS, and pushes a repo with a ready EAS workflow; the user adds `EXPO_TOKEN` and their Apple/Google accounts.
   No platform cost, no secrets on PicoPaaS.
3. **Later, if (2) gets use:** B2 on-device preview from a job pod, with a QR code in the run summary.

## Open questions for Chas

- Is a store-ready binary the goal, or is "runs on my phone" enough (PWA / Expo Go)?
- OK for Kaisen to generate a GitHub Actions workflow that calls a third-party service (Expo) with the user's token?
- Measure first: does an Expo web export build inside the Kaisen runtime's memory and boot limits? (throwaway build,
  one Haiku run — inside the eval spend policy?)
- Any appetite for a paid Expo/Codemagic account owned by PicoPaaS? Not recommended: it would make PicoPaaS the
  builder of record and pay for other people's builds.

## Sources

- Expo pricing and plans: https://expo.dev/pricing, https://docs.expo.dev/billing/plans/,
  https://docs.expo.dev/billing/usage-based-pricing/
- Codemagic pricing: https://docs.codemagic.io/billing/pricing/
- GitHub Actions runner pricing: https://docs.github.com/en/billing/reference/actions-runner-pricing
- iOS web push: https://webkit.org/?p=13878, https://www.magicbell.com/blog/pwa-ios-limitations-safari-support-complete-guide
