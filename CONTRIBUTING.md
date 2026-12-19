# Contributing to Ringmeow

Thanks for helping! Ringmeow is a small project made by John in his spare
time, so please be patient.

- **Ideas and questions:** start a discussion at
  https://github.com/Ringmeow/Ringmeow/discussions/1
- **Bugs:** open an issue with your Ringmeow version (Dashboard > About),
  your system (Raspberry Pi OS, Debian, WSL or Docker) and the steps to see
  the problem. Leave out phone numbers, passwords and pairing codes.
- **Security problems:** never in public. Follow [SECURITY.md](SECURITY.md).
- **Code changes:** please open an issue or discussion first, so we can agree
  the approach. Pull requests must:
  - pass the tests (`go test ./...` and `go vet ./...`; the release workflow
    shows exactly how they are run);
  - add or update tests for any new or changed behaviour;
  - follow the coding style: Go code formatted with `gofmt`, shell scripts
    passing `shellcheck`;
  - keep security first: no new network listeners, permissions or data
    collection without discussion;
  - be your own work, licensed under GPL-3.0 like the rest of Ringmeow.

Every change is tested automatically before a release, and John approves
every release.
