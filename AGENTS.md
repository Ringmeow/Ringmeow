# Development instructions

- Maintain one universal Ringmeow.deb for amd64 and arm64 Debian and 64-bit Raspberry Pi OS. Do not revive discontinued native platforms.
- Preserve credentials, MFA, linked sessions, ports and firewall configuration on upgrades. Never expose secrets or private signing keys.
- Verify signed packages, compatibility, rollback and offline dependency availability before installation. Do not install arbitrary uploaded packages as root.
- Test installation, upgrade, removal, backup/restore, firewall and security on both architectures. Distinguish CI tests from physical hardware tests. Do not claim tests passed without evidence.
- Consult authorized internal development notes when available; record progress and blockers privately. Use a development branch for implementation and do not publish untested releases.
- Keep confidential plans and private development out of this public repository.
