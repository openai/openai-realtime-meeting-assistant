# Delivering a Linux build

The CI workflow builds a Linux amd64 archive on Ubuntu 24.04. To deliver a
build, push a stable version tag such as `v1.2.3` on the reviewed commit. The
tag must match `vMAJOR.MINOR.PATCH` with three numeric components.

CI runs the checks again on the tagged commit, including a scan for reachable
Go vulnerabilities. It unpacks the archive and starts the server on loopback
without an API key. After the checks pass, download
`meeting-assistant-linux-amd64.tar.gz` from the tag's **Actions → CI** run.
The archive expires according to the repository's artifact retention policy.
The workflow has read-only repository access and does not publish a GitHub
Release or deploy a server.

## Run the archive

Use Ubuntu 24.04 on amd64 or a compatible Linux system with the Opus runtime
(`libopus0` on Ubuntu). Extract the archive into an empty directory.

```sh
tar -xzf meeting-assistant-linux-amd64.tar.gz
cd meeting-assistant
./meeting-assistant -addr 127.0.0.1:3000
```

Open <http://127.0.0.1:3000> in your browser. The demo has no authentication.
See the bundled README for optional Realtime setup and room controls.
