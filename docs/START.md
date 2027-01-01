# Start here

PicoPaaS runs your app, or one you build here, on its own HTTPS address, with no servers to look after. It's a simple platform for your own or your team's apps. Sign-up is approved by an administrator, so expect a short wait before you can deploy.

## What you get

- **A live HTTPS address in about a minute.** Give it a container image, or start from a template.
- **A database and file storage on a tick.** Add a MySQL database or a bucket, then wire it in with references such as `DATABASE_URL: ${{ db.url }}`.
- **Backups.** Where an admin has enabled them, turn on daily encrypted backups for an app and restore from its page.
- **Automatic rollback.** If a new image won't start, the platform returns to the last good version. You can also roll back by hand.
- **Your own domain.** Add a custom domain with a free certificate. It works behind Cloudflare too.
- **Teams.** Share a project with teammates so they can deploy and manage its apps.
- **Kaisen (Preview).** Describe an app in words and Claude builds and deploys it. It needs your own Anthropic API key.

## Three ways to deploy

### From a template

1. Open **Templates** in the left tree and click **Use this template**.
2. Choose the project, review the prefilled form and set any empty secrets.
3. Click **Create app**.

### Your own image

1. Open your project > **Apps** and click **New app**.
2. Enter a **Name**, an **Image** (such as `nginxinc/nginx-unprivileged:alpine`) and the **Container port**.
3. Tick **Add-ons** if you want a database or bucket, then click **Create app**.

### With Kaisen

Describe the app in words and Kaisen builds it. See [Build an app with Kaisen](#build-an-app-with-kaisen-preview) below.

From a template or your own image, you get back a working HTTPS URL, typically in about a minute.

## Build an app with Kaisen (Preview)

Describe the app you want in plain words. Kaisen, powered by Claude, writes the code and its tests, deploys it as a normal PicoPaaS app, and changes it whenever you ask.

### What you need

Your own Anthropic API key, saved in your project's **Kaisen > Settings** (press **Test Anthropic** to check it). Model cost goes to your Anthropic account, and the project's spend caps ($2 per run, $8 per day, $30 per build by default) stop a build early. Our recent test builds cost from about $0.01 to $0.07.

### Build it

1. Click **New app**, then **Build with Kaisen** (or **New build** on your project's Kaisen page).
2. Name it and write a brief: what the screen shows, what data it must remember, and what is out of scope. Stuck? Pick one of the **Starters**, or press **Improve brief** for a suggested rewrite.
3. Press **Start building** and follow along in the build's conversation. If Kaisen asks a question, answer it in the box at the bottom.
4. When it's done, open your app from **Live app and preview**. It has its own HTTPS URL, logs and settings, like any other app.

### Change it

Type what you want changed in the box under the conversation, and Kaisen edits and redeploys the same app. One change per message works best: each message is a run, and runs cost money.

### Good to know

- Tick **Confirm the plan first** to approve Kaisen's plan before it writes any code.
- Every run saves a restore point, so you can go back if a change goes wrong.
- Built apps run one web process, plus scheduled jobs Kaisen declares in `kaisen.json`. Email goes through an HTTPS email API with a key you provide (no direct SMTP).
- Script builds from a terminal or CI with [`picopaas kaisen`](CLI.md#kaisen-preview).

## After it's live

- **App page.** Click the app for its URL, status, usage gauges and logs (**Refresh logs** or **Auto-refresh**).
- **Settings.** The app page links to **Settings**: image, port, env vars, add-ons, custom domain, backups and delete.
- **Env vars and secrets.** Changing one restarts the app. A value can embed `${{ db.url }}`-style references, filled in at deploy time.
- **Updates.** Push a new image to the same tag and the app redeploys automatically. You can turn that off in Settings.
- **Rollback.** **Recent versions** on the app page lists past images. Click **Roll back** on one.

## Limits at a glance

| Resource | Default |
|---|---|
| Memory | 384 MB |
| CPU | 200m |
| Image size | 512 MB |
| Database | 50 MB |
| Blob storage bucket | 100 MB |
| One env var value | 8 KiB |

The number of apps is also capped per account and project. See [Quotas](USER_GUIDE.md#10-quotas).

## Do more

- [Command-line client](CLI.md) and [REST API](API.md)
- [Deploy from a YAML spec](USER_GUIDE.md#4-yaml-spec-reference)
- [Env vars and references](USER_GUIDE.md#5-env-vars-and-references)
- [Custom domains](USER_GUIDE.md#11a-custom-domains) and [using Cloudflare](USER_GUIDE.md#behind-cloudflare)
- [Backups](USER_GUIDE.md#7b-backups) and [versions and rollback](USER_GUIDE.md#versions-and-rollback)
- [Projects and teams](USER_GUIDE.md#15-projects-teams)
- [Kaisen](USER_GUIDE.md#16-kaisen)
- [Verified app recipes](RECIPES.md)
- [Troubleshooting](USER_GUIDE.md#13-troubleshooting)
