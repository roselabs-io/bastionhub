# Contributing

Rose Labs maintains this tool for its own use. You are welcome to fork it and change your copy under the terms of the licence.

Pull requests are not accepted and are closed without review.

Bug reports are welcome as issues. They are read; a fix is not promised.

## Local checks

`just audit` runs OSV-Scanner over the Go module dependencies. When OSV-Scanner 2.7.1 is not on the `PATH`, the recipe downloads the release for the platform and checks its SHA-256 before running it. It needs the network.
