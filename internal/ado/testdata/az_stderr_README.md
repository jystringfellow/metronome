# Captured az stderr

Each `az_stderr_*.txt` file is the complete stderr of one real, failed `az` run. They were captured on
2026-12-09 with azure-cli 2.94.1 and the azure-devops extension 1.0.12 (the release wheel from
`Azure/azure-devops-cli-extension` tag `20261117.1`, sha256 `03ad7844…cdcb88755`), each run in a fresh
`AZURE_CONFIG_DIR`. Unless noted, the command was the work item type read the publisher makes:

```sh
az devops invoke --org https://dev.azure.com/example --area wit --resource workitemtypes \
  --route-parameters project=acme type=Task --http-method GET --api-version 7.1 --detect false --output json
```

The organization (`example`), project (`acme`), tenant, subscription and installation IDs were synthetic
when captured. The only server-supplied ID, the user GUID in `token_rejected`, was replaced with
`00000000-0000-0000-0000-0000000000a1`. Nothing else was edited.

| File | How it was produced |
|------|---------------------|
| `login_missing` | No account and no `AZURE_DEVOPS_EXT_PAT`. |
| `login_expired` | `azureProfile.json` holds a user account, but az cannot obtain a token for it, which is what happens when the login has expired. The extension swallows the token error (`azext_devops/dev/common/services.py`, `get_token_from_az_login`) and prints the same message as `login_missing`. In this environment the token request to `login.microsoftonline.com` was refused, so no AADSTS response was observed. |
| `no_subscription` | `azureProfile.json` with an empty subscription list. The output is the same message as above. |
| `subscription_unknown` | `az account set --subscription 00000000-0000-0000-0000-000000000001` with no matching subscription. |
| `account_login` | `az account show` with no account. |
| `token_rejected` | `AZURE_DEVOPS_EXT_PAT=notarealtoken` against the real service, using the WIQL POST the publisher sends. ADO answers 401 `TF400813` (an invalid PAT), but az prints no HTTP status. |
| `network_dns` | `HTTPS_PROXY=http://proxy.metronome.invalid:3128` (the proxy name does not resolve) with a PAT set. |
| `network_refused` | `HTTPS_PROXY=http://127.0.0.1:1` with a PAT set. |
| `network_unreachable` | `HTTPS_PROXY=http://[2001:db8::1]:3128` (a documentation address with no route) with a PAT set. |

A missing az binary produces no stderr. `TestAZPreHTTPClassification` reproduces it by running `runAZ`
with an empty `PATH`.
