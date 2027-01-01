"""Shared setup for the installer and container script tests.

The tests run the shell code with dash, which is /bin/sh on Debian and Ubuntu.
bash accepts names and syntax that dash rejects, so there is no fallback: a
machine without dash fails here instead of passing with another shell.
"""
from pathlib import Path
import shutil

DASH = shutil.which("dash")
if DASH is None:
    raise RuntimeError("these tests need dash. Install it, or run them in a Debian container.")


def write_command(bin_dir, name, body, interpreter="/bin/sh"):
    """Write an executable stub. Put bin_dir first on PATH to use it.

    A shell function cannot stand in for a command with a hyphen in its name:
    dash rejects the definition.
    """
    bin_dir = Path(bin_dir)
    bin_dir.mkdir(parents=True, exist_ok=True)
    path = bin_dir / name
    path.write_text("#!%s\n%s\n" % (interpreter, body))
    path.chmod(0o755)
    return path
