# Start here

PicoPaaS puts a small project on the internet with its own HTTPS address, no servers to run. It is for side projects, demos and prototypes. Sign-up is approved by an administrator, so expect a short wait before you can deploy.

## What you get

- **A live HTTPS address in about a minute.** Give it a container image, or start from a template.
- **A database and file storage on a tick.** Add a MySQL database or a bucket, then wire it in with references such as `DATABASE_URL: ${{ db.url }}`.
- **Backups.** Where an admin has enabled them, turn on daily encrypted backups for an app and restore from its page.
- **Automatic rollback.** If a new image won't start, the platform returns to the last good version. You can also roll back by hand.
- **Your own domain.** Add a custom domain with a free certificate. It works behind Cloudflare too.
- **Teams.** Share a project with teammates so they can deploy and manage its apps.
- **Kaisen (Preview).** Describe an app in words and Claude builds and deploys it. It needs your own Anthropic API key.

## Three ways to deploy

**From a template**
1. Open **Templates** in the left tree and click **Use this template**.
2. Choose the project, review the prefilled form and set any empty secrets.
3. Click **Create app**.

**Your own image**
1. Open your project > **Apps** and click **New app**.
2. Enter a **Name**, an **Image** (such as `nginxinc/nginx-unprivileged:alpine`) and the **Container port**.
3. Tick **Add-ons** if you want a database or bucket, then click **Create app**.

**With Kaisen**
1. Add your Anthropic API key under your project's **Kaisen > Settings**, then press **Test Anthropic**.
2. Click **New app**, then **Build with Kaisen** (or **New build** on the Kaisen page).
3. Enter a name and a brief, then click **Start building**.

Your app is deployed and you get back a working HTTPS URL, typically in about a minute.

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
