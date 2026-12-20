# agent/pi

The locked install of the [Pi](https://www.npmjs.com/package/@earendil-works/pi-coding-agent)
coding-agent harness for curral's agent container image (`docker build --target agent .`).

`package.json` pins Pi exactly; `package-lock.json` pins every transitive
dependency with its integrity hash. The image installs it with

```sh
npm ci --omit=dev --ignore-scripts
```

into `/opt/curral/agent/pi` and links `/usr/local/bin/pi` to
`node_modules/.bin/pi`, so two builds of the same curral commit get the same
Pi code. The image's curral is built with `-tags agent` (the chat agent is
not in the default build); outside the image, run the same `npm ci` here and
put `agent/pi/node_modules/.bin` on `PATH` (see `docs/agent.md`). `npm ci` fails if the lockfile and `package.json` disagree, so the
CI `docker` job catches a stale lockfile.

No install scripts run. The only dependency that declares one is `protobufjs`
(via `@google/genai`); its `postinstall` only prints a version-range warning
and is not needed at run time.

## Upgrading Pi

1. Set the new version in `package.json` (exact, no `^`/`~`).
2. Regenerate the lockfile with the npm that ships with the image's Node
   (`NODE_VERSION` in the `Dockerfile`), from the repository root:

   ```sh
   docker run --rm -u "$(id -u):$(id -g)" -e HOME=/tmp \
     -v "$PWD/agent/pi:/w" -w /w node:24.24.0-trixie-slim \
     npm install --package-lock-only --ignore-scripts --no-audit --no-fund
   ```

   Check the diff for new packages with `"hasInstallScript": true` and decide
   whether skipping their scripts is still safe.
3. Rebuild and smoke-test the image:

   ```sh
   docker build --target agent -t curral:agent .
   docker run --rm --entrypoint pi curral:agent --version
   echo '{"id":"1","type":"get_state"}' \
     | docker run --rm -i --entrypoint pi curral:agent --mode rpc --no-session
   ```

4. Run the end-to-end test against a stub model, since a Pi upgrade can change
   the RPC protocol curral speaks:

   ```sh
   CURRAL_E2E_AGENT=stub go test -tags "duckdb_arrow agent" -run TestAgentE2E -v -timeout 30m ./cmd/curral
   ```

5. Update the Pi version the docs say curral was checked against.

Dependabot opens weekly pull requests for this directory; treat them the same
way (steps 3 to 5, and step 2 if its lockfile was not produced by the image's
npm major).
