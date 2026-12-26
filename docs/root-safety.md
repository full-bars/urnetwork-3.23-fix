# Uninstall as root on Unix

Keep provider state beneath the service account’s home. Intermediate links
such as `~/current -> ~/data` may point inside that home. For custom binaries
outside the home, use a physical directory path. If preflight reports an
escape or an invalid path, check the service definition and correct the
path before retrying. The provider and its timers are still in place.
