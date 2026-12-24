# Making a release

This page is for the person who makes releases. It goes from a tag to a published release, shows how anyone can rebuild one, and says what to do when the signing key is lost.

A tag such as `v1.2.3` starts the [release workflow](../.github/workflows/release.yml). It waits for the CI of the same commit, builds twice on two systems, compares the checksums and makes a **draft**. You sign the list of checksums on your own machine, check the draft and publish it. The signing key never goes to GitHub.

## What a release holds

| Files | What they are |
|---|---|
| `{{cli}}_<os>_<arch>.tar.gz`, `.zip` for Windows | The programs, six archives with two files each |
| `{{cli}}-verify_<os>_<arch>`, `.exe` for Windows | The verifier that the installers run, six files |
| `install.sh`, `install.ps1` | The installers, with the checksum of each verifier in them |
| `LICENSE`, `THIRD-PARTY-LICENSES.txt` | The licences |
| `SHA256SUMS` | The checksum of every file above |
| `SHA256SUMS.sig` | Your signature of that list, 64 bytes |

The systems are `linux`, `darwin` and `windows`, each for `amd64` and `arm64`.

## What you need

- A Linux or macOS machine.
- Git, Go, and the GitHub command line tool `gh`, signed in with write access to the repository. Run `gh repo set-default` once, so that `gh` uses the right repository.
- OpenSSL 3 for the key. Check with `openssl version`. The `openssl` that comes with macOS is a different program and does not do this.

## Once, before the first release

1. Make the signing key on your own machine, outside every repository. It asks for a passphrase.

```sh
openssl genpkey -algorithm ed25519 -aes-256-cbc -out release-key.pem
```

2. Keep two copies of `release-key.pem` offline, in two places, and the passphrase apart from them. Without the key and the passphrase, [installed servers cannot be updated](#when-the-key-is-lost).
3. Print the public key.

```sh
openssl pkey -in release-key.pem -pubout -outform DER | tail -c 32 | base64
```

4. Put that line into `release_public_key` in `product.json` of the product repository, and commit it there.
5. In this repository, move the `product` submodule to that commit, run `make product`, and commit the submodule and the generated files. `make product` ends with an error while the new files are not committed. This is expected the first time.

Every other empty value of `product.json` must be filled in too. The workflow stops while one is missing.

## Make a release

### 1. Both relays answer

Do this first. A release tells every new server to use both default relays, so **without two healthy relays there is no release**. Their addresses are `DefaultRelayURL` and `SecondRelayURL` in [brand_gen.go](../internal/brand/brand_gen.go).

```sh
sed -nE 's/.*(DefaultRelayURL|SecondRelayURL) *= *"wss:\/\/([^"]+)"/\2/p' internal/brand/brand_gen.go |
while read -r host; do
  curl -fsS --max-time 10 "https://$host/healthz" >/dev/null && echo "ok $host" || echo "NOT ANSWERING $host"
done
```

You must see two lines that start with `ok`.

### 2. Run what CI cannot

The tests with Claude Code need a signed-in Claude Code, so only you can run them. They use your plan. Run them on the commit that you are going to tag, with a version that [Claude Code](claude-code.md) names as new enough, and write the version into the release notes.

```sh
claude --version
go test -count=1 -tags=agent ./test/agent/claudecode/...
```

### 3. Tag

The commit must be on `main`, with a CI run that succeeded or is still running. A tag is `v1.2.3`, or `v1.2.3-rc.1` for a pre-release. The version must be newer than the last release, because no server installs an older one.

```sh
git switch main && git pull
git tag -a v1.2.3 -m v1.2.3
git push origin v1.2.3
```

### 4. Wait for the draft

```sh
gh run list --workflow release.yml --limit 1
gh run watch <run id>
```

At the end there is a draft release for the tag. If there is none, see [When something fails](#when-something-fails).

### 5. Build it yourself and compare

You are about to sign these files. Sign only what you can build yourself. Start with a new clone, so that nothing of your working folder gets in. The folders `../rebuild`, `../rebuild-files` and `../to-sign` must not be left from an earlier release.

```sh
git clone --recurse-submodules --branch v1.2.3 "$(git remote get-url origin)" ../rebuild
cd ../rebuild
GOTOOLCHAIN="go$(sed -n 's/^go //p' go.mod)" go run ./tools/release build -tag v1.2.3 -out ../rebuild-files
gh release download v1.2.3 --pattern SHA256SUMS --dir ../to-sign
cmp ../rebuild-files/SHA256SUMS ../to-sign/SHA256SUMS && echo same
```

You must see `same`. **If not, do not sign.** Find out why first: compare the two lists with `diff`.

### 6. Sign

Stay in `../rebuild`. OpenSSL asks for the passphrase and hands the key to the tool through a pipe, so no unprotected copy is written to disk.

```sh
openssl pkey -in /path/to/release-key.pem |
  go run ./tools/release sign -key - ../to-sign/SHA256SUMS
gh release upload v1.2.3 ../to-sign/SHA256SUMS.sig
```

The tool refuses a key that does not match the public key in the programs.

### 7. Check the draft

```sh
go run ./tools/release verify v1.2.3
```

It downloads every file of the draft and checks them with the same code as the updater. It refuses a missing, extra or changed file and a wrong signature. When all is well, it prints the command that publishes the release. It publishes nothing itself.

### 8. Publish

Run the command that `verify` printed. It looks like this:

```sh
gh release edit v1.2.3 --draft=false --latest
```

A pre-release is published with `--prerelease` instead, so that no installer and no server takes it. Never publish a draft that `verify` did not accept.

### 9. Look at the result

On a test machine, run the install command of the [README](../README.md). On a server with the previous version, run `{{cli}} update --check`, then `{{cli}} update`.

After the first release, tick the lines about releases in the [security checklist](SECURITY-CHECKLIST.md). The evidence is [release.yml](../.github/workflows/release.yml), [workflows_test.go](../internal/ci/workflows_test.go), [main_test.go](../tools/release/main_test.go) and this page.

## When something fails

Never move or reuse a tag that has been published. Release a new version instead.

| What you see | What to do |
|---|---|
| `there is no CI run for this commit` | Run `gh workflow run ci.yml --ref v1.2.3`, wait until it has succeeded, then `gh run rerun <release run id>`. |
| `the newest CI run of this commit did not succeed` | Fix the cause on `main` and tag the new commit. If the run was only cancelled or a runner broke, `gh run rerun <CI run id>`, then rerun the release. |
| The step `No value of product.json is missing` fails | Fill in the values that it lists, then tag the new commit. |
| `the two builds differ: no release` | Do not release. The log lists the files that differ. |
| `a release of this tag exists already` | If it is a draft: `gh release delete v1.2.3`, then rerun. This keeps the tag. |
| `verify` fails | Do not publish. Delete the draft, find out how the file changed, and start again. |

To delete a tag that was never published: `git push origin :refs/tags/v1.2.3` and `git tag -d v1.2.3`.

## Rebuild a release

Anyone can check that a release was built from the public sources. On Linux or macOS:

```sh
git clone --recurse-submodules --branch v1.2.3 <repository URL> source
cd source
GOTOOLCHAIN="go$(sed -n 's/^go //p' go.mod)" go run ./tools/release build -tag v1.2.3 -out ../files
cat ../files/SHA256SUMS
```

The lines must equal the `SHA256SUMS` of the release. Use the official Go toolchain. A Go that a system package has changed can give other bytes, even with the same version number.

## When the key is lost

Lost means: no copy of the key is left, or nobody knows the passphrase. Installed servers accept only signatures of the old key, and there is no way to replace it from outside. They cannot update by themselves again.

1. Make a new key and put its public key into `product.json`, as in [Once, before the first release](#once-before-the-first-release).
2. Make a release with a higher version number.
3. Tell every user to run the install command of the README again. It installs the new programs over the old ones, with the new key. Say so in the release notes and on the website. Old servers answer `{{cli}} update` with `Signature check failed`.

### When the key is stolen

Whoever has the key can sign files that installed servers accept. They also need a way to put those files on the release page, so act on both.

1. Secure the GitHub accounts with write access: end sessions, change passwords and tokens.
2. Check every published release: [rebuild it](#rebuild-a-release) and compare. Remove what differs.
3. Do the three steps above with a new key.
4. Publish a security advisory on the repository, and say that servers must be installed again. Servers that still hold the old public key stay at risk until they are installed again. To turn their update check off meanwhile, set `"update_check": false` in `config.json`.
