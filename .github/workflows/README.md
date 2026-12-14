# Debian releases

Run the Debian workflow on the development branch with publication disabled. Check both architectures, the security audit, firewall and service jobs, backup and restore, and antivirus results. Test the setup script separately.

After approval, run the Debian workflow on the verified main revision with publication enabled. It signs the universal package with GitHub build provenance and verifies the signature and rollback upgrade before publication. Dispatch the installer workflow separately to publish the checked script. Review changes on the live branch before changing its expected commit.
