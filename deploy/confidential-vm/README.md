# Reproducible AMD SEV-SNP Confidential VM Builder (`allowedMeasurementsHex`)

Builds a minimal, SSH-free, root-shell-free initramfs (`rdinit=/bin/nektar`) from Nektar's static `CGO_ENABLED=0` Go binary and computes the 48-byte (`96`-hex) SHA-384 AMD SEV-SNP Launch Measurement pinned in `SkillManifest.allowedMeasurementsHex`.

## Usage (Linux CI / Build Host)

```bash
pip install sev-snp-measure
OVMF_PATH=/usr/share/ovmf/OVMF.amdsev.fd \
KERNEL_PATH=/boot/vmlinuz \
VCPUS=2 VCPU_TYPE=EPYC-v4 \
./deploy/confidential-vm/build-uki.sh
```

Output (`dist/confidential-vm/measurement.json`):
- `initramfs.cpio.gz` — deterministic cpio archive (`SOURCE_DATE_EPOCH` pinned, zero shell/SSH daemon).
- `measurementHex` — exact 96-hex SHA-384 digest passed to:
  ```bash
  nektar skill publish --wasm ./my-skill.wasm --name my-skill --price 10 --allow-measurement <96-hex>
  ```

## Security Properties Enforced by `internal/tee.VerifyQuote`
1. **AMD Hardware Root of Trust (`ARK -> ASK -> VCEK`):** Verified in pure Go via `github.com/google/go-sev-guest/verify`.
2. **`VMPL == 0`:** Rejects quotes generated from lower-privileged guest VMPL levels.
3. **`Policy.Debug == false`:** Rejects any VM whose host hypervisor can decrypt guest RAM.
4. **`Policy.MigrateMA == false`:** Rejects any VM with migration-agent state cloning enabled.
5. **`Measurement ∈ allowedMeasurementsHex`:** Ensures unmodified Nektar binary enforcing Pay-Per-Call + atomic `nkr1` + `tm_bbox` settlement before `wazero.Execute`.
