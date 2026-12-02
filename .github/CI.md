# CI checks

Pull requests targeting `main` or `fix/v3.23-custom` run the **merge-quality all pull requests**
check, including documentation-only changes. It scans tracked files for merge
conflict markers. The build workflow skips documentation-only pull requests.

To block merges when the marker check fails, add **merge-quality all pull
requests** to the repository's required status checks or ruleset. The check
must have run before GitHub can offer it for selection. The existing
**merge-quality marker sweep** check remains part of the build workflow.
