#!/usr/bin/env python3
"""Offline decryption of Ratchet "RFIDO7Z v1" FIDO2 PRF archive exports.

A Ratchet encrypted-Pod workspace export is a `.7z.fido` file produced by the
browser's WebCrypto client from a plain `.7z` stream served by the Control
Plane. This CLI recovers the plain `.7z` archive without any Ratchet server or
browser domain, for 100% offline disaster recovery using your FIDO2 hardware
security key (e.g. YubiKey 5) over USB.

Usage:
    scripts/decrypt-fido-archive.py <input.7z.fido> [-o output.7z]
    scripts/decrypt-fido-archive.py <input.7z.fido> --inspect
    scripts/decrypt-fido-archive.py <input.7z.fido> --prf-output-b64 <b64>

The `--inspect` flag prints the parsed public header JSON using only the Python
standard library. The `--prf-output-b64` flag supplies the 32-byte WebAuthn PRF
(`hmac-secret`) output directly (base64url), for automated tests; otherwise the
CLI derives it from your security key via CTAP2 (`python-fido2`).

Dependencies: `cryptography` (always) and `fido2` (only for hardware keys):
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


def get_prf_output_from_key(header):
    """Derive the 32-byte WebAuthn PRF (hmac-secret) output from a USB FIDO2 key."""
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

    prf_salt = b64url_decode(header["prf_salt"])
    ctap_salt = hashlib.sha256(b"WebAuthn PRF\x00" + prf_salt).digest()
    credential_id = b64url_decode(header["credential_id"])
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
            "allowCredentials": [{"type": "public-key", "id": credential_id}],
            "userVerification": uv_policy,
            "extensions": {"hmacGetSecret": {"salt1": ctap_salt}},
        }
        try:
            selection = client.get_assertion(options)
            resp = selection.get_response(0)
        except Exception as exc:
            last_err = exc
            continue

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

        if not prf_output or len(prf_output) < 32:
            raise SystemExit("error: security key did not return a 32-byte hmac-secret (PRF) output")
        return bytes(prf_output[:32])

    if last_err is not None:
        raise SystemExit("error: FIDO2 assertion failed (is the original security key plugged in?): %s" % last_err)
    raise SystemExit("error: no connected FIDO2 security key supports the CTAP2 hmac-secret extension")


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

    if args.prf_output_b64:
        prf_output = b64url_decode(args.prf_output_b64)
    else:
        prf_output = get_prf_output_from_key(header)

    if len(prf_output) < 32:
        raise SystemExit("error: WebAuthn PRF output must be at least 32 bytes")
    prf_output = prf_output[:32]

    hkdf_salt = b64url_decode(header["hkdf_salt"])
    if len(hkdf_salt) != 32:
        raise SystemExit("error: invalid hkdf_salt (expected 32 bytes)")

    key = derive_key(prf_output, hkdf_salt, header["rp_id"], header["credential_id"])
    try:
        plaintext = decrypt_chunks(data, header, key, offset)
    finally:
        # Best-effort key wipe.
        key = b"\x00" * 32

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
