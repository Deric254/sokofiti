import 'dart:convert';
import 'dart:typed_data';

import 'package:crypto/crypto.dart';

/// Lowercase hex SHA-256 of the exact bytes that will be uploaded (`sensor_hash`).
String sensorHash(Uint8List jpeg) => sha256.convert(jpeg).toString();

/// The binding in the form Google's classic Play Integrity API needs as its nonce:
/// base64url (no padding) of SHA-256(`nonce:sensorHash`). Must equal the server's `BindingNonce`.
String bindingNonce(String nonce, String sensorHash) {
  final digest = sha256.convert(utf8.encode('$nonce:$sensorHash')).bytes;
  return base64Url.encode(digest).replaceAll('=', '');
}

/// The hex form (`requestHash` for the standard API; the dev attestation token suffix).
/// Must equal the server's `Binding`.
String bindingHex(String nonce, String sensorHash) =>
    sha256.convert(utf8.encode('$nonce:$sensorHash')).toString();

/// RFC 3339 with the device's UTC offset, e.g. `2026-10-18T12:00:00+03:00`.
/// Dart's own toIso8601String omits the offset for local times, which the server requires.
String rfc3339WithOffset(DateTime t) {
  final l = t.toLocal();
  final o = l.timeZoneOffset;
  String two(int v) => v.toString().padLeft(2, '0');
  final sign = o.isNegative ? '-' : '+';
  final oh = two(o.inMinutes.abs() ~/ 60);
  final om = two(o.inMinutes.abs() % 60);
  return '${l.year.toString().padLeft(4, '0')}-${two(l.month)}-${two(l.day)}'
      'T${two(l.hour)}:${two(l.minute)}:${two(l.second)}$sign$oh:$om';
}
