# Root and files of the provider account

The provider usually runs as an ordinary account and its files are in that
account's home. The account can change them at any time, so root does not trust
them.

## Updates

When root updates such a provider, it works in the install directory with the
rights of the account that owns the directory. New files belong to that account.
`urnet-tools` runs the provider's `--version` as the owner of the file.

An account can run a provider from the directory of another account. Root updates it
only when the file there is a provider build and only root and the owner of the
directory can change the path. Otherwise the update stops with "refusing to
replace". Run the installer as the owner of the directory.

Root also changes a user unit, its drop-in and its timer with the rights of the
account.

In a directory that only root can change, root replaces a file only when it is a
provider build, and the new file belongs to root. `urnet-tools` and `urnet-docker`
do not count as provider builds. A process of root must be a
provider build as well, because any account can start a setuid program under the
name `urnetwork`.

macOS does not tell `urnet-tools` which account runs a provider. There, commands
that start the provider binary run it as the owner of its directory.

"Permission denied" during a root update means that the account may not write its
own install directory, often after a manual copy with `sudo`. Check who owns the
directory.

## Root's own copy of urnet-tools

`/usr/local/bin/urnet-tools`, `urtop` and `urlogs` are launchers. Root runs its own
copy, `/usr/local/libexec/urnetwork/urnet-tools`. The account that owns the
install runs the copy in its install directory. An update by root brings both
copies to the same version. After an update by the account, root's copy follows
when the account has passwordless `sudo`, and otherwise at the next update by root.

An older install gets the launchers at the next `update` with the new release. The
first run by root still starts the old file. An install in a directory only root
can change keeps plain links. So does a host where another account can change
`/usr/local`, for example with some Homebrew setups.

`/usr/local/bin/urnetwork` and `/usr/local/bin/provider` still point into the
install directory. Do not run them as root when an ordinary account owns it.

## Uninstall as root on Unix

Keep provider state beneath the service account’s home. Intermediate links
such as `~/current -> ~/data` may point inside that home. For custom binaries
outside the home, a symlinked parent such as `/usr/local` is followed only when
only root can change every directory on the path. A binary path that is relative
or not clean is left in place with a warning. Outside the home, root removes a
binary only when its Go build information names the provider module. If preflight reports an
escape or an invalid path, check the service definition and correct the
path before retrying. The provider and its timers are still in place.
