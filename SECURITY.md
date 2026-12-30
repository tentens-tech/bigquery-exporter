# Security Policy

## Supported Versions

Security fixes are released for the latest minor version.

| Version        | Supported          |
| -------------- | ------------------ |
| latest release | :white_check_mark: |
| older releases | :x:                |

## Reporting a Vulnerability

We take security bugs seriously. Thank you for reporting them in private.

### How to Report

**Please do not report security vulnerabilities through public GitHub issues.**

Report them through GitHub Security Advisories:
[**Report a vulnerability**](https://github.com/tentens-tech/bigquery-exporter/security/advisories/new)
(the "Security" tab of the repository, then "Report a vulnerability").

Please include:

- **Type of issue** (e.g., denial of service, information disclosure, privilege escalation)
- **Paths of the source files** related to the issue
- **Version** (tag, commit or image digest)
- **Configuration** needed to reproduce the issue (environment variables, job files). Remove private data first
- **Step-by-step instructions** to reproduce the issue
- **Proof-of-concept or exploit code** (if possible)
- **Impact of the issue**, and how an attacker could use it

### What to Expect

- **Acknowledgment**: We confirm that we received your report within 48 hours.
- **Communication**: We keep you informed about our progress.
- **Resolution**: We aim to fix critical issues within 90 days of the report.
- **Credit**: If you like, we name you in the public advisory.

## Verifying Releases

Every release image is built by the release workflow (`.github/workflows/release.yml`) and published to
`ghcr.io/tentens-tech/bigquery-exporter`. Images are signed with [cosign](https://github.com/sigstore/cosign)
using keyless signing (Sigstore, GitHub OIDC identity), so there is no key to manage.

### Image signature

Use cosign v3 or newer. Signatures are stored in the Sigstore bundle format, which cosign uses by default since v3.
Older versions can report `no signatures found`.

```sh
cosign verify ghcr.io/tentens-tech/bigquery-exporter:v1.0.0 \
  --certificate-identity-regexp '^https://github.com/tentens-tech/bigquery-exporter/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Replace `v1.0.0` with the tag you run. For reproducible deployments, pin the image by digest
(`ghcr.io/tentens-tech/bigquery-exporter@sha256:...`).

### Build provenance

Images and release binaries have a GitHub build provenance attestation:

```sh
gh attestation verify oci://ghcr.io/tentens-tech/bigquery-exporter:v1.0.0 --repo tentens-tech/bigquery-exporter
gh attestation verify bigquery-exporter_v1.0.0_linux_amd64.tar.gz --repo tentens-tech/bigquery-exporter
```

The images also carry the BuildKit provenance attestation (`mode=max`).

### SBOM

Images have an SPDX SBOM, attached as an OCI attestation:

```sh
docker buildx imagetools inspect ghcr.io/tentens-tech/bigquery-exporter:v1.0.0 \
  --format '{{ json .SBOM }}'
```

### Binary checksums

Release binaries come with a `checksums.txt` file:

```sh
sha256sum --check --ignore-missing checksums.txt
```

## Security Considerations

### Job files

Job files are trusted code. The exporter runs any SQL in them with the rights of its service account. It doesn't check
that a query only reads data.

- Let only trusted people change the job files or the ConfigMap that holds them, and review every change.
- A person who can change a job file can read everything the service account can read, and publish it on `/metrics`.
- A bad query can cost a lot of money. Set `MAX_BYTES_BILLED` and a daily quota on the project.

### Google Cloud credentials

- Prefer Workload Identity, or the service account of the machine, to key files.
- Grant only `roles/bigquery.jobUser` on the project that runs the queries and read roles on the data, see
  [IAM roles](README.md#iam-roles). Prefer single datasets to the whole project.
- Keep a credentials file readable only for the user that runs the exporter. Don't build it into an image.

### HTTP Endpoint

`/metrics` and `/health` are served on `METRICS_PORT` (default `8080`) without authentication or TLS. `/metrics` shows
the results of your queries.

- Don't expose the port outside the cluster. Use Kubernetes network policies to restrict access.
- Bind it to localhost (`LISTEN_ADDRESS=127.0.0.1`) when only a local scraper needs it.
- Don't export query texts, user emails or other private data in labels.

### Logs

Errors from BigQuery are logged as they are and can name projects, tables and columns. `LOG_LEVEL=debug` also logs the
text of every query.

### Test settings

`BIGQUERY_EMULATOR_HOST` is for tests only. It sends all queries to the given address without authentication, and plain
HTTP is the default. Never set it in production.

## Security Best Practices

### For Operators

1. **Keep Updated**: Regularly update to the latest version
2. **Verify Images**: Verify the cosign signature and pin images by digest
3. **Network Policies**: Restrict access to the metrics port
4. **Least Privilege**: Run as non-root with `readOnlyRootFilesystem`, `allowPrivilegeEscalation: false` and dropped capabilities
   (the published image already runs as UID `1010` and writes nothing to disk)

### For Contributors

1. **No Private Data**: Use only public datasets and invented names in examples, tests and issues
2. **Code Review**: All changes require code review before merging
3. **Security Testing**: Include security-focused tests for new features
4. **Static Analysis**: Run `make lint` (golangci-lint with gosec) and `make vuln` (govulncheck)

## Security Updates

Security updates are released as patch versions and announced in:

- GitHub Security Advisories
- Release notes

## Attribution

We would like to thank the following people for reporting security issues:

*None yet - be the first!*
