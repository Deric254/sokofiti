import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:sokofiti_capture/sokofiti_capture.dart';

// Known-answer vectors shared with the Go server (backend/internal/attest/attest_test.go),
// computed independently with Python's hashlib. If these fail, uploads will fail attestation.
const _nonce = '11111111-1111-4111-8111-111111111111';
final _hash = 'a' * 64;

void main() {
  test('binding matches the server byte for byte', () {
    expect(bindingHex(_nonce, _hash), 'fcc0562339f8981e647102f5f70222b3574f1c202c4d34feb3c26225ebf400eb');
    expect(bindingNonce(_nonce, _hash), '_MBWIzn4mB5kcQL19wIis1dPHCAsTTT-s8JiJev0AOs');
    expect(bindingNonce(_nonce, _hash).contains('='), isFalse);
  });

  test('sensorHash is lowercase hex SHA-256', () {
    expect(sensorHash(Uint8List.fromList(utf8.encode('abc'))),
        'ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad');
  });

  test('rfc3339WithOffset carries an offset and round-trips the instant in any time zone', () {
    final t = DateTime.utc(2026, 10, 18, 9, 30, 15);
    final s = rfc3339WithOffset(t);
    expect(RegExp(r'^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}[+-]\d{2}:\d{2}$').hasMatch(s), isTrue, reason: s);
    expect(DateTime.parse(s).toUtc(), t);
  });

  test('dev attestation token has the format the dev server expects', () async {
    final token = await DevAttestationProvider().token(nonce: _nonce, sensorHash: _hash);
    expect(token, 'dev-attestation:${bindingHex(_nonce, _hash)}');
  });
}
