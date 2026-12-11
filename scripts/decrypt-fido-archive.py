#!/usr/bin/env python3
"""Offline decryption of Ratchet "RFIDO7Z v1" FIDO2 PRF archive exports.

A Ratchet encrypted-Pod workspace export is a `.7z.fido` file produced by the
browser's WebCrypto client from a plain `.7z` stream served by the Control
Plane. This CLI recovers the plain `.7z` archive without any Ratchet server or
browser domain, for 100% offline disaster recovery.

Decryption factors (any one works):
  * any enrolled FIDO2 hardware security key (e.g. YubiKey 5) over USB, or
  * the 256-bit Offline Recovery Key (`--recovery` / `--recovery-key`).

Usage:
    scripts/decrypt-fido-archive.py <input.7z.fido> [-o output.7z]
    scripts/decrypt-fido-archive.py <input.7z.fido> --inspect
    scripts/decrypt-fido-archive.py <input.7z.fido> --prf-output-b64 <b64> [--credential-id <b64url>]
    scripts/decrypt-fido-archive.py <input.7z.fido> --recovery
    scripts/decrypt-fido-archive.py <input.7z.fido> --recovery-key <RATCHET-RK-...>

The `--inspect` flag prints the parsed public header JSON using only the Python
standard library. The `--prf-output-b64` flag supplies the 32-byte WebAuthn PRF
(`hmac-secret`) output directly (base64url), for automated tests; against a
`vault_envelope` archive use `--credential-id` to select the matching slot.

Dependencies: `cryptography` (always) and `fido2` (only for hardware keys).
The Offline Recovery Key path needs only `cryptography`:
    pip install fido2 cryptography
"""

import argparse
import base64
import getpass
import hashlib
import json
import os
import re
import struct
import sys
import tempfile

MAGIC = b"RFIDO7Z\x01"
KDF_INFO_PREFIX = b"ratchet-fido-7z-v1:"
DEFAULT_CHUNK_SIZE = 1048576
MAX_HEADER_LEN = 65536
GCM_TAG_LEN = 16
GCM_NONCE_LEN = 12


def b64url_decode(s):
    """Decode base64url (with or without padding)."""
    s = str(s)
    return base64.urlsafe_b64decode(s + "=" * (-len(s) % 4))


def b64url_encode(b):
    return base64.urlsafe_b64encode(b).rstrip(b"=").decode("ascii")


def b64loose_decode(s):
    """Decode base64 accepting both standard (`+/`) and base64url (`-_`) alphabets
    with or without `=` padding (mirrors Go's DecodeBase64Loose)."""
    s = str(s).strip()
    if not s:
        raise ValueError("empty base64 string")
    s = s.rstrip("=")
    # Normalize to the base64url alphabet, then urlsafe-decode.
    s = s.replace("+", "-").replace("/", "_")
    return base64.urlsafe_b64decode(s + "=" * (-len(s) % 4))


def parse_recovery_key(s):
    """Normalize and decode a 256-bit Offline Recovery Key into 32 raw bytes."""
    s = str(s).upper().strip()
    s = re.sub(r"[\s-]", "", s)
    if s.startswith("RATCHETRK"):
        s = s[len("RATCHETRK"):]
    if len(s) != 52:
        raise ValueError("invalid recovery key length")
    try:
        raw = base64.b32decode(s + "=" * (-len(s) % 8))
    except Exception as exc:
        raise ValueError("invalid recovery key encoding: %s" % exc)
    if len(raw) != 32:
        raise ValueError("invalid recovery key encoding")
    return raw


def parse_header(data):
    """Validate magic + header length and return (header_dict, ciphertext_offset)."""
    if len(data) < 12:
        raise SystemExit("error: archive is too short (missing magic/header length)")
    if data[:8] != MAGIC:
        raise SystemExit("error: not a RFIDO7Z v1 archive (bad magic)")
    header_len = struct.unpack(">I", data[8:12])[0]
    if not 1 <= header_len <= MAX_HEADER_LEN:
        raise SystemExit("error: invalid header length %d" % header_len)
    offset = 12 + header_len
    if len(data) < offset + GCM_TAG_LEN:
        raise SystemExit("error: archive is truncated (no ciphertext)")
    try:
        header = json.loads(data[12:offset].decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise SystemExit("error: invalid header JSON: %s" % exc)
    return header, offset


def inspect_file(path):
    with open(path, "rb") as f:
        data = f.read()
    header, offset = parse_header(data)
    print(json.dumps(header, indent=2, sort_keys=False))


def derive_key(prf_output, hkdf_salt, rp_id, credential_id_b64):
    from cryptography.hazmat.primitives import hashes
    from cryptography.hazmat.primitives.kdf.hkdf import HKDF

    info = KDF_INFO_PREFIX + rp_id.encode("utf-8") + b":" + credential_id_b64.encode("utf-8")
    hkdf = HKDF(algorithm=hashes.SHA256(), length=32, salt=hkdf_salt, info=info)
    return hkdf.derive(prf_output)


def decrypt_chunks(data, header, key, offset):
    from cryptography.hazmat.primitives.ciphers.aead import AESGCM

    nonce_prefix = b64url_decode(header["nonce_prefix"])
    if len(nonce_prefix) != 7:
        raise SystemExit("error: invalid nonce_prefix (expected 7 bytes)")

    chunk_size = header.get("chunk_size") or DEFAULT_CHUNK_SIZE
    if not 1024 <= chunk_size <= 16777216:
        raise SystemExit("error: invalid chunk_size %r" % (chunk_size,))

    aesgcm = AESGCM(key)
    remaining = data[offset:]
    out = bytearray()
    chunk_index = 0
    prefix_and_header = data[:offset]

    while remaining:
        if len(remaining) < GCM_TAG_LEN:
            raise SystemExit("error: truncated chunk (missing GCM tag)")
        if len(remaining) > chunk_size + GCM_TAG_LEN:
            chunk = remaining[: chunk_size + GCM_TAG_LEN]
            final_flag = b"\x00"
        else:
            chunk = remaining
            final_flag = b"\x01"

        nonce = nonce_prefix + struct.pack(">I", chunk_index) + final_flag
        aad = prefix_and_header if chunk_index == 0 else b""
        try:
            plaintext = aesgcm.decrypt(nonce, chunk, aad)
        except Exception as exc:
            raise SystemExit("error: decryption failed on chunk %d (wrong key / tampered archive): %s" % (chunk_index, exc))

        out += plaintext
        remaining = remaining[len(chunk):]
        chunk_index += 1

    return bytes(out)


def unwrap_vault_key_with_prf(user, cred_id_b64, prf_bytes, wrapped_b64):
    """AES-256-GCM unwrap the 32-byte Vault P-256 private key using a hardware
    key's WebAuthn PRF (`hmac-secret`) output."""
    from cryptography.hazmat.primitives import hashes
    from cryptography.hazmat.primitives.ciphers.aead import AESGCM
    from cryptography.hazmat.primitives.kdf.hkdf import HKDF

    kek = HKDF(
        algorithm=hashes.SHA256(),
        length=32,
        salt=cred_id_b64.encode("utf-8"),
        info=b"ratchet-vault-prf-v1:" + user.encode("utf-8"),
    ).derive(prf_bytes)
    raw = b64loose_decode(wrapped_b64)
    return AESGCM(kek).decrypt(
        raw[:12],
        raw[12:],
        b"ratchet-prf-slot-v1:" + user.encode("utf-8") + b":" + cred_id_b64.encode("utf-8"),
    )


def unwrap_vault_key_with_recovery(user, rk_str, salt_b64, wrapped_b64, iterations=100000):
    """AES-256-GCM unwrap the 32-byte Vault P-256 private key using the 256-bit
    Offline Recovery Key (PBKDF2-HMAC-SHA256)."""
    from cryptography.hazmat.primitives import hashes
    from cryptography.hazmat.primitives.ciphers.aead import AESGCM
    from cryptography.hazmat.primitives.kdf.pbkdf2 import PBKDF2HMAC

    rk = parse_recovery_key(rk_str)
    salt = b64loose_decode(salt_b64)
    raw = b64loose_decode(wrapped_b64)
    kek = PBKDF2HMAC(
        algorithm=hashes.SHA256(),
        length=32,
        salt=salt,
        iterations=iterations,
    ).derive(rk)
    return AESGCM(kek).decrypt(
        raw[:12],
        raw[12:],
        b"ratchet-recovery-slot-v1:" + user.encode("utf-8"),
    )


def unseal_archive_key_ecies(vault_priv32, rp_id, sealed_b64):
    """ECIES-unseal the 32-byte archive key using the unwrapped Vault private key."""
    from cryptography.hazmat.primitives import hashes
    from cryptography.hazmat.primitives.asymmetric import ec
    from cryptography.hazmat.primitives.ciphers.aead import AESGCM
    from cryptography.hazmat.primitives.kdf.hkdf import HKDF

    priv = ec.derive_private_key(int.from_bytes(vault_priv32, "big"), ec.SECP256R1())
    raw = b64loose_decode(sealed_b64)
    if len(raw) < 125:
        raise SystemExit("error: sealed archive key envelope too short")
    eph_pub_bytes = raw[:65]
    nonce = raw[65:77]
    ct = raw[77:]
    eph_pub = ec.EllipticCurvePublicKey.from_encoded_point(ec.SECP256R1(), eph_pub_bytes)
    shared = priv.exchange(ec.ECDH(), eph_pub)
    aes_key = HKDF(
        algorithm=hashes.SHA256(),
        length=32,
        salt=eph_pub_bytes,
        info=b"ratchet-fido-7z-ecies-v1:" + rp_id.encode("utf-8"),
    ).derive(shared)
    return AESGCM(aes_key).decrypt(nonce, ct, b"fido7z-archive-key-v1:" + rp_id.encode("utf-8"))


def _extract_prf_output(resp):
    ext_res = getattr(resp, "client_extension_results", None) or getattr(resp, "extension_results", None)
    prf_output = None
    if ext_res is not None:
        hmac_res = getattr(ext_res, "hmac_get_secret", None)
        if hmac_res is not None:
            prf_output = getattr(hmac_res, "output1", None)
            if prf_output is None and isinstance(hmac_res, dict):
                prf_output = hmac_res.get("output1")
        if prf_output is None and isinstance(ext_res, dict):
            sub = ext_res.get("hmacGetSecret") or ext_res.get("hmac-secret")
            if isinstance(sub, dict):
                prf_output = sub.get("output1") or sub.get(1)
            elif isinstance(sub, (bytes, bytearray)):
                prf_output = bytes(sub)
    return prf_output


def _resp_credential_id(resp):
    """Read which credential answered, handling both python-fido2 v1 (object)
    and v2 (dict) `PublicKeyCredentialDescriptor` shapes."""
    cred = getattr(resp, "credential", None)
    if cred is None:
        return None
    if isinstance(cred, dict):
        raw = cred.get("id")
        if raw is None:
            raw = cred.get("credential_id")
    else:
        raw = getattr(cred, "id", None)
    if isinstance(raw, str):
        try:
            raw = b64loose_decode(raw)
        except Exception:
            return None
    if isinstance(raw, (bytes, bytearray)):
        return bytes(raw)
    return None


def get_prf_output_from_key(header, allow_credentials, prf_salt):
    """Derive the 32-byte WebAuthn PRF (hmac-secret) output from a USB FIDO2 key
    and return (resp_credential_id_b64, prf_output_bytes) identifying the key."""
    try:
        from fido2.client import Fido2Client, UserInteraction
        from fido2.ctap2.extensions import HmacSecretExtension
        from fido2.hid import CtapHidDevice
    except ImportError as exc:
        raise SystemExit(
            "The `fido2` package is required to decrypt with a hardware key.\n"
            "Install it with:  pip install fido2 cryptography\n"
            "(%s)" % exc
        )

    try:
        from fido2.client import DefaultClientDataCollector
    except ImportError:
        DefaultClientDataCollector = None

    class CliInteraction(UserInteraction):
        def prompt_up(self):
            sys.stderr.write("Touch your FIDO2 security key...\n")
            sys.stderr.flush()

        def request_pin(self, permissions, rd_id):
            return getpass.getpass("FIDO2 PIN: ")

        def request_uv(self, permissions, rd_id):
            sys.stderr.write("Perform user verification on your FIDO2 security key...\n")
            sys.stderr.flush()

    ctap_salt = hashlib.sha256(b"WebAuthn PRF\x00" + prf_salt).digest()
    rp_id = header["rp_id"]
    origin = "https://" + rp_id
    uv_policy = "required" if header.get("uv") else "discouraged"

    devices = list(CtapHidDevice.list_devices())
    if not devices:
        raise SystemExit("error: no FIDO2 security keys found over USB/HID")

    last_err = None
    for dev in devices:
        ext = HmacSecretExtension(allow_hmac_secret=True)
        if DefaultClientDataCollector is not None:
            collector = DefaultClientDataCollector(origin=origin, verify=lambda _rp, _orig: True)
            client = Fido2Client(
                dev,
                client_data_collector=collector,
                user_interaction=CliInteraction(),
                extensions=[ext],
            )
        else:
            client = Fido2Client(
                dev,
                origin=origin,
                verify=lambda _rp, _orig: True,
                user_interaction=CliInteraction(),
                extensions=[ext],
            )

        if "hmac-secret" not in getattr(client.info, "extensions", ()):
            continue

        options = {
            "challenge": os.urandom(32),
            "rpId": rp_id,
            "allowCredentials": allow_credentials,
            "userVerification": uv_policy,
            "extensions": {"hmacGetSecret": {"salt1": ctap_salt}},
        }
        try:
            selection = client.get_assertion(options)
            resp = selection.get_response(0)
        except Exception as exc:
            last_err = exc
            continue

        prf_output = _extract_prf_output(resp)
        if not prf_output or len(prf_output) < 32:
            raise SystemExit("error: security key did not return a 32-byte hmac-secret (PRF) output")

        resp_cred = _resp_credential_id(resp)
        if resp_cred is not None:
            return b64url_encode(resp_cred), bytes(prf_output[:32])
        if len(allow_credentials) == 1:
            return allow_credentials[0]["id"], bytes(prf_output[:32])
        raise SystemExit("error: could not determine which FIDO2 credential answered")

    if last_err is not None:
        raise SystemExit("error: FIDO2 assertion failed (is an enrolled security key plugged in?): %s" % last_err)
    raise SystemExit("error: no connected FIDO2 security key supports the CTAP2 hmac-secret extension")


def _find_slot(credentials, cred_id_b64):
    cred_id_b64 = str(cred_id_b64).strip()
    for slot in credentials:
        if str(slot.get("credential_id", "")).strip() == cred_id_b64:
            return slot
    try:
        want = b64loose_decode(cred_id_b64)
    except Exception:
        return None
    for slot in credentials:
        try:
            if b64loose_decode(str(slot.get("credential_id", ""))) == want:
                return slot
        except Exception:
            continue
    return None


def _legacy_decrypt(data, header, offset, prf_output):
    if len(prf_output) < 32:
        raise SystemExit("error: WebAuthn PRF output must be at least 32 bytes")
    prf_output = prf_output[:32]
    hkdf_salt = b64url_decode(header["hkdf_salt"])
    if len(hkdf_salt) != 32:
        raise SystemExit("error: invalid hkdf_salt (expected 32 bytes)")
    key = derive_key(prf_output, hkdf_salt, header["rp_id"], header["credential_id"])
    try:
        return decrypt_chunks(data, header, key, offset)
    finally:
        key = b"\x00" * 32


def decrypt_archive(data, header, offset, args):
    ve = header.get("vault_envelope")

    # Offline Recovery Key mode (needs only `cryptography`).
    if args.recovery or args.recovery_key:
        rk = args.recovery_key
        if not rk:
            rk = getpass.getpass("Offline Recovery Key (RATCHET-RK-...): ")
        if not isinstance(ve, dict):
            raise SystemExit("error: archive has no vault_envelope; cannot decrypt with an Offline Recovery Key")
        try:
            vault_priv = unwrap_vault_key_with_recovery(
                str(ve.get("user") or header.get("rp_id") or ""),
                rk,
                ve.get("recovery_salt_b64", ""),
                ve.get("recovery_wrapped_key", ""),
                int(ve.get("pbkdf2_iter") or 100000),
            )
        except ValueError as exc:
            raise SystemExit("error: invalid recovery key: %s" % exc)
        archive_key = unseal_archive_key_ecies(vault_priv, header["rp_id"], ve["sealed_key_b64"])
        return decrypt_chunks(data, header, archive_key, offset)

    # vault_envelope flow (multi-key + recovery-capable archives).
    if isinstance(ve, dict) and ve.get("sealed_key_b64") and ve.get("credentials"):
        creds = ve["credentials"]
        if args.prf_output_b64:
            prf_output = b64loose_decode(args.prf_output_b64)
            cred_id_b64 = (args.credential_id or "").strip()
            if not cred_id_b64:
                if len(creds) == 1:
                    cred_id_b64 = str(creds[0].get("credential_id", "")).strip()
                else:
                    raise SystemExit("error: multiple enrolled keys in vault_envelope; pass --credential-id to select one")
        else:
            # Hardware key: allow ALL enrolled credentials so whichever key is
            # plugged in (primary or backup) will respond.
            allow = []
            for slot in creds:
                entry = {"type": "public-key", "id": slot["credential_id"]}
                if slot.get("transports"):
                    entry["transports"] = slot["transports"]
                allow.append(entry)
            prf_salt = b64loose_decode(ve.get("prf_salt_b64") or header.get("prf_salt", ""))
            cred_id_b64, prf_output = get_prf_output_from_key(header, allow, prf_salt)

        slot = _find_slot(creds, cred_id_b64)
        if slot is None:
            # Clean fallback: the answered credential matches the legacy header
            # credential but is absent from vault_envelope -> legacy direct path.
            if cred_id_b64 == str(header.get("credential_id", "")).strip():
                return _legacy_decrypt(data, header, offset, prf_output)
            raise SystemExit("error: credential %s not found in vault_envelope credentials" % cred_id_b64)

        vault_priv = unwrap_vault_key_with_prf(
            str(ve.get("user") or ""),
            cred_id_b64,
            prf_output,
            slot["wrapped_key"],
        )
        archive_key = unseal_archive_key_ecies(vault_priv, header["rp_id"], ve["sealed_key_b64"])
        return decrypt_chunks(data, header, archive_key, offset)

    # Legacy v1 flow (single credential, direct PRF-derived key).
    if args.prf_output_b64:
        prf_output = b64loose_decode(args.prf_output_b64)
    else:
        allow = [{"type": "public-key", "id": header["credential_id"]}]
        _, prf_output = get_prf_output_from_key(header, allow, b64url_decode(header["prf_salt"]))
    return _legacy_decrypt(data, header, offset, prf_output)


def write_atomic(path, data):
    directory = os.path.dirname(os.path.abspath(path)) or "."
    fd, tmp = tempfile.mkstemp(prefix=".decrypt-", dir=directory)
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(data)
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def main(argv=None):
    ap = argparse.ArgumentParser(
        description="Decrypt a Ratchet RFIDO7Z v1 FIDO2 PRF workspace export offline."
    )
    ap.add_argument("input", help="path to the .7z.fido archive")
    ap.add_argument("-o", "--output", help="output .7z path (default: input minus '.fido')")
    ap.add_argument("--inspect", action="store_true", help="print the parsed public header JSON and exit")
    ap.add_argument("--prf-output-b64", help="base64url 32-byte PRF output (for automated tests, bypasses the key)")
    ap.add_argument("--credential-id", help="base64url credential ID selecting a vault_envelope slot when --prf-output-b64 is used")
    ap.add_argument("--recovery-key", help="decrypt offline with a 256-bit Offline Recovery Key (RATCHET-RK-...)")
    ap.add_argument("--recovery", action="store_true", help="prompt interactively for the Offline Recovery Key (no shell history)")
    args = ap.parse_args(argv)

    if args.inspect:
        inspect_file(args.input)
        return 0

    with open(args.input, "rb") as f:
        data = f.read()

    header, offset = parse_header(data)

    try:
        from cryptography.hazmat.primitives.ciphers.aead import AESGCM  # noqa: F401
    except ImportError as exc:
        raise SystemExit(
            "The `cryptography` package is required for decryption.\n"
            "Install it with:  pip install fido2 cryptography\n"
            "(%s)" % exc
        )

    plaintext = decrypt_archive(data, header, offset, args)

    output = args.output
    if not output:
        output = re.sub(r"\.fido$", "", args.input)
        if output == args.input:
            output = args.input + ".7z"

    write_atomic(output, plaintext)
    print("Wrote %s (%d bytes)" % (output, len(plaintext)))
    return 0


if __name__ == "__main__":
    sys.exit(main())
