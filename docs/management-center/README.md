# Management Center patch for Amazon Quick quota

The general CPA management page is a separately built, single-file app. The
[Amazon Quick quota patch](amazonquick-quota-v1.29.2.patch) targets upstream
Management Center v1.29.2 (`3866a16878b04c19627ef0db06a33f5cd79878cf`). It reuses
the credential card's quota display and sends a read-only
`GET /v8/management/credentials/quota` for native Amazon Quick accounts. Accounts
with a legacy quota plugin keep their existing plugin route. A disabled native
Quick account can still be inspected without enabling it for inference.

## Build

From the CPA checkout, using Bun 1.4.3 and Node.js 24:

```sh
patch_file="$PWD/docs/management-center/amazonquick-quota-v1.29.2.patch"
git clone --branch v1.29.2 --depth 1 \
  https://github.com/router-for-me/Cli-Proxy-API-Management-Center.git
cd Cli-Proxy-API-Management-Center
git apply --check "$patch_file"
git apply "$patch_file"
bun install --frozen-lockfile
bun test tests/pluginQuota.test.ts
VERSION=1.29.2+amazonquick-quota bun run build
```

Deploy `dist/index.html` as `management.html` in CPA's configured
`MANAGEMENT_STATIC_PATH` directory. Back up the previous asset first and disable
management panel auto-updates for deployments that use this patched build.
Refresh the browser after replacing the asset. If upgrading Management Center,
review the patch against the new source instead of using the old build.
