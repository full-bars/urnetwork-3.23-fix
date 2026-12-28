# Uninstall as root on Unix

Keep provider state beneath the service account’s home. Intermediate links
such as `~/current -> ~/data` may point inside that home. For custom binaries
outside the home, a symlinked parent such as `/usr/local` is followed only when
only root can change every directory on the path. A binary path that is relative
or not clean is left in place with a warning. Outside the home, root removes a
binary only when its Go build information names the provider module. If preflight reports an
escape or an invalid path, check the service definition and correct the
path before retrying. The provider and its timers are still in place.
