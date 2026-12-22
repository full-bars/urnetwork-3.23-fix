# BringYour Provider Binary

This package implements the provider binary. To install a provider, use the [main README](../README.md). This page is for people who build it from source.

The two commands most people use (`provider --help` lists every command and flag):

```
Usage:
    provider auth ([<auth_code>] | --user_auth=<user_auth> [--password=<password>])
    provider provide [--port=<port>]
        [--api_url=<api_url>]
        [--connect_url=<connect_url>]
```

The `--user_auth`/`--password` login flags belong to `provider auth` (and `provider auth-provide`); `provider provide` does not take them.

## Build and Run Locally

From this directory:

```
go build -o provider .
./provider
```

## Community Build

The community build is the stock provider. It does not contain the changes in this repository.

BringYour hosts a build on DockerHub ([bringyour/community-provider](https://hub.docker.com/repository/docker/bringyour/community-provider/general)). You can set up Warp to follow this image so that when an image is pushed to block `g4`, your hosts will update to the new image and run the new code. Using the community build with Warp is completely optional, but it can be an easy way to keep your provider up to date with the latest. BringYour tests the builds on blocks `beta`, `g1`, `g2`, and `g3`. Of course you can follow those blocks also if you want to run more cutting edge code.

See [community-provider-warp-example/anyhost](community-provider-warp-example/anyhost) for example Warp systemd units. You will need to build and install `warpctl` on the target host.

## Pre-built binaries

The provider binaries on the [releases page](https://github.com/full-bars/urnetwork-3.23-fix/releases) are not signed. You will need to add a signing exemption for various platforms, to allow the binary to be run.

**macOS**

```
xattr -d com.apple.quarantine provider
```

