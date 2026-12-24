# Security checklist

Every security promise of this project, with what proves it. The [threat model](threat-model.md) says what these promises do not cover.

## How to read it

- A ticked box means that a test or document for the promise exists. It does not record a test run. CI runs the tests of this repository on Linux, macOS and Windows ([workflow](../.github/workflows/ci.yml)). Some tests are written for one system only.
- An open box names who owes the proof: a planned piece of work, such as `M35-S2`, or the project owner.
- "Tested in the private service repository" means that the test belongs to the hosted service, whose code is not public.

## Connections

- [x] A session between the app and the server is encrypted end to end with Noise IK, inside whatever carries it.
  - [internal/transport/noise/transport_test.go](../internal/transport/noise/transport_test.go): `TestF02_A1_goLegReplaysAllVectorsByteIdentical`
  - [internal/daemon/wire_core_test.go](../internal/daemon/wire_core_test.go): `TestF02_A4_wiredDaemonRejectsUnpairedRevokedAndTokenDevicesNoRPC`
- [x] The server's connection to the push gateway uses TLS 1.2 or newer and verifies the certificate.
  - [internal/push/sender_test.go](../internal/push/sender_test.go): `TestF08_B_gatewayTLSMinimum12AndVerified`
- [x] A direct connection to the server uses TLS 1.2 or newer.
  - [internal/transport/direct/direct_test.go](../internal/transport/direct/direct_test.go): `TestF04_A1_tlsMinVersionSet`
- [x] The server's connection to the relay uses TLS 1.2 or newer.
  - [internal/transport/relayclient/tls_test.go](../internal/transport/relayclient/tls_test.go): `TestF37_relayClientRefusesAServerWithTLS11AtMost`, `TestF37_relayClientAcceptsAServerWithTLS12`
- [ ] The deployed relay and gateway offer TLS 1.3. Owner: project owner.
- [x] A self-hosted server that uses a relay needs no inbound port.
  - [internal/daemon/wire_relay_test.go](../internal/daemon/wire_relay_test.go): `TestF03_A1_pairedDeviceHelloThroughRelayDaemonNoListener`
  - [test/harness/harness_test.go](../test/harness/harness_test.go): `TestHarness_RelayPathDaemonListensOnNoPort`
- [x] A hosted workspace has no public address.
  - Tested in the private service repository.
- [x] The server makes outbound connections only to these places, and to whatever your own tools contact.
  - The configured relays.
  - The push gateway.
  - The release host, for update checks, which you can turn off.
  - Let's Encrypt, only in direct mode with an automatic certificate.
  - The control plane, only from a hosted workspace.
  - Every source file that can open a connection is listed with where it goes, and a new one fails: [test/security/outbound_test.go](../test/security/outbound_test.go): `TestOutbound_theSourcesAndTheTableAgree`
  - Update checks turned off: [internal/update/handlers_test.go](../internal/update/handlers_test.go): `TestF05_B_updateCheckDisabledByConfig`
  - No automatic certificate outside its mode: [internal/transport/direct/modes_test.go](../internal/transport/direct/modes_test.go): `TestF04_A1_domainWithCertFilesUsesFilesNotACME`, `TestF04_A1_behindProxyWithDomainHasNoTLSAndNoACME`
  - No control plane unless hosted with a credential: [internal/hosted/bootstrap_test.go](../internal/hosted/bootstrap_test.go): `TestF32_notHostedMakesNoRequest`; [internal/hosted/packages_test.go](../internal/hosted/packages_test.go): `TestF32_aServerThatIsNotHostedReadsNoFileAndReportsNothing`; [test/security/outbound_test.go](../test/security/outbound_test.go): `TestOutbound_aHostedServerWithoutACredentialMakesNoRequest`

## Access

- [x] Every request passes one permission check that is generated from the protocol schema.
  - [internal/rpc/permissions_test.go](../internal/rpc/permissions_test.go): `TestF27_B_tableEqualsRawSchemaParse`
  - [internal/daemon/handlers_coverage_test.go](../internal/daemon/handlers_coverage_test.go): `TestF27_B_registeredHandlersPlusDeferredEqualGeneratedTable`
  - [test/integration/roles_test.go](../test/integration/roles_test.go): `TestF27_1_allMethodsAndRolesMatchTheTable`
- [x] A method that the table does not list is refused.
  - [internal/rpc/authorize_test.go](../internal/rpc/authorize_test.go): `TestF27_A1_unlistedMethodDeniedInEveryState`
- [x] The local sockets (pipes on Windows) for the command line and for agent hooks are open to the server's user only.
  - [internal/ctl/ctl_unix_test.go](../internal/ctl/ctl_unix_test.go): `TestF05_A1_socketAndDirectoryOwnerOnly`
  - [internal/hook/server_unix_test.go](../internal/hook/server_unix_test.go): `TestSocketAndDirectoryAreOwnerOnly`
  - [internal/platform/windows/pipe_windows_test.go](../internal/platform/windows/pipe_windows_test.go): `TestF05_A1_namedPipeAclIsOwnerOnly`
  - [internal/hook/server_windows_test.go](../internal/hook/server_windows_test.go): `TestPipeAccessListAdmitsOnlyTheCurrentUser`
- [x] A hook call needs the token of its own session.
  - [internal/hook/server_test.go](../internal/hook/server_test.go): `TestOnlyTheRightTokenReachesTheHandler`
  - [internal/session/run_test.go](../internal/session/run_test.go): `TestF13_hookTokenReachesOnlyTheAgentProcess`

## Files

- [x] A path is resolved and kept inside the project, also through `..` and symbolic links.
  - [internal/fs/confine/confine_test.go](../internal/fs/confine/confine_test.go): `TestF11_A4_resolverDeniesDotDotSegmentAbsoluteNulBackslashDriveUNCADS`
  - [internal/fs/confine/confine_unix_test.go](../internal/fs/confine/confine_unix_test.go): `TestF11_A4_deniesEscapingAndAbsoluteSymlinks`
  - [internal/fs/confine/confine_windows_test.go](../internal/fs/confine/confine_windows_test.go): `TestF11_A4_deniesEscapingAndAbsoluteSymlinks`
  - [internal/fs/confine/confine_write_unix_test.go](../internal/fs/confine/confine_write_unix_test.go): `TestF11_A4_writeSideDeniesEscapingAndAbsoluteSymlinks`
  - [internal/fs/confine/confine_write_windows_test.go](../internal/fs/confine/confine_write_windows_test.go): `TestF11_A4_writeSideDeniesEscapingAndAbsoluteSymlinks`
- [x] Every method that takes a path is tried against the whole daemon with paths that try to get out.
  - [test/security/paths_test.go](../test/security/paths_test.go): `TestPaths_everyPathFieldOfTheSchemaHasACase`, `TestPaths_noHostileValueGetsOut`, `TestPaths_aLinkInEveryPartOfAPathDoesNotLeadOut`

## Secrets

- [x] Stored secret values are encrypted on disk. The database as a whole is not, see [Security and trust](security.md).
  - [internal/vault/vault_test.go](../internal/vault/vault_test.go): `TestRoundTripKeepsPlaintextOffDisk`
  - [internal/secret/secret_test.go](../internal/secret/secret_test.go): `TestF06_B_tamperAndWrongAADFail`
- [x] Test runs search the server's logs for planted secrets, in CI too.
  - [test/gate_test.go](../test/gate_test.go): `TestB_fixtureSecretLogScanAcrossTestRuns`
- [x] Secret values are not written to the audit log.
  - [test/integration/audit_test.go](../test/integration/audit_test.go): `TestF28_2_noSecretIsKeptAnywhere`
- [x] A push request holds no readable prompt, command, path or code.
  - [internal/push/sender_test.go](../internal/push/sender_test.go): `TestF08_A3_gatewayBodyHasOnlyAllowedFieldsNoSentinelStringsSealedDecryptsInTest`
- [x] No secret reaches crash output, also when a request handler fails badly.
  - [test/security/leaks_test.go](../test/security/leaks_test.go): `TestLeaks_aPanicWithASecretInItsParamsLeaksNothing`
- [x] One long scenario puts a marked secret in every place where one can enter, and finds it nowhere it should not be.
  - [test/security/leaks_test.go](../test/security/leaks_test.go): `TestLeaks_oneLongScenarioLeavesNoSecretWhereItDoesNotBelong`

## Rate limits

- [x] Pairing: an invitation stops working after 5 wrong attempts.
  - [internal/invite/f06_test.go](../internal/invite/f06_test.go): `TestF06_A4_fiveWrongThenRightTokenRefused`
- [x] Relay: connection attempts are limited per server and IP address.
  - [internal/transport/relay/limits_test.go](../internal/transport/relay/limits_test.go): `TestF03_edge_21stAttemptPerMinuteGets4429`
- [x] Sign-in links for hosted accounts are limited.
  - Tested in the private service repository.
- [x] Push notifications are limited per device.
  - Tested in the private service repository.

## Releases and dependencies

- [x] The updater verifies the release signature before it replaces anything.
  - [internal/update/update_test.go](../internal/update/update_test.go): `TestF05_A3_tamperedSignature`, `TestF05_A3_signedWithAnotherKeySignatureCheckFailed`
- [x] The installers verify the release before they unpack it.
  - [test/installer/installer_unix_test.go](../test/installer/installer_unix_test.go): `TestF05_A3_shellInstallerTamperedSignatureStops`, `TestF05_A3_shellInstallerWrongKeyStops`
  - [test/installer/installer_test.go](../test/installer/installer_test.go): `TestF05_A3_powershellInstallerVerifiesBeforeUnpacking`
- [ ] Published releases are signed. Owner: `M35-S4`.
- [ ] A release has programs for six system and processor pairs, and a second build gives the same checksums. Owner: `M35-S4`.
- [ ] The release signing key is kept offline. Owner: `M35-S4`.
- [ ] A release stops when a required check fails. Owner: `M35-S4`.
- [x] The programs link only dependencies from a fixed list.
  - [internal/daemon/deps_test.go](../internal/daemon/deps_test.go): `TestB_dependencyAllowlistOverGoListDepsCmd`
- [x] Dependencies are checked for known vulnerabilities with `govulncheck`.
  - [Makefile](../Makefile) and [.github/workflows/ci.yml](../.github/workflows/ci.yml)
- [x] There is a list of the licences of the dependencies.
  - [THIRD-PARTY-LICENSES.txt](../THIRD-PARTY-LICENSES.txt)
  - [tools/licences/main_test.go](../tools/licences/main_test.go): `TestCheckCommittedFile`

## Hosted service

- [x] Our access to hosted workspaces is limited to support and security incidents, and the privacy policy says so.
  - The privacy policy of the hosted service.
- [x] Outgoing traffic of a hosted workspace is restricted, and the rules are tested.
  - Tested in the private service repository.
- [ ] The privacy policy matches what the apps and services actually send and keep. Owner: project owner.

## Review and launch

- [ ] Someone has reviewed the [threat model](threat-model.md). Owner: project owner.
- [x] Pairing, proofs and role checks are fuzzed. CI runs the starting inputs of these fuzz tests; longer runs are by hand.
  - [internal/pairing/fuzz_test.go](../internal/pairing/fuzz_test.go): `FuzzPairing`
  - [internal/transport/noise/fuzz_test.go](../internal/transport/noise/fuzz_test.go): `FuzzHandshake`
  - [internal/proof/fuzz_test.go](../internal/proof/fuzz_test.go): `FuzzProof`
  - [internal/rpc/fuzz_test.go](../internal/rpc/fuzz_test.go): `FuzzEnvelope`
- [x] The relay is load tested. CI runs a scaled version with 500 pipes; the run with 5,000 pipes on a 512 MB machine is by hand, see [performance](performance.md).
  - [test/soak/main.go](../test/soak/main.go), the load tool
  - [test/soak/smoke_test.go](../test/soak/smoke_test.go): `TestF03_scaledIdlePipesSmoke`
- [x] The control plane is load tested.
  - Tested in the private service repository.
- [ ] [SECURITY.md](../SECURITY.md) has an address for reports. Before launch, replace the address token in that file. Owner: project owner.
- [ ] The iOS and macOS apps have a store listing, a privacy label and notes for the reviewer, and are approved. Owner: `M35-S6`.
- [ ] The Android app has a store listing, a data safety form and notes for the reviewer, and is approved. Owner: `M35-S7`.
