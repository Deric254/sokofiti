import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';

import 'models.dart';
import 'proof.dart';

/// Produces a device-attestation token bound to one nonce and one image.
abstract class AttestationProvider {
  Future<String> token({required String nonce, required String sensorHash});
}

/// Google Play Integrity through a platform channel. The Kotlin side is in
/// docs/CAPTURE_PROTOCOL.md (it is a few lines in MainActivity).
class PlayIntegrityProvider implements AttestationProvider {
  PlayIntegrityProvider({MethodChannel? channel})
      : _channel = channel ?? const MethodChannel('com.sokofiti/play_integrity');

  final MethodChannel _channel;

  @override
  Future<String> token({required String nonce, required String sensorHash}) async {
    try {
      final t = await _channel.invokeMethod<String>('requestToken', <String, String>{
        'nonce': bindingNonce(nonce, sensorHash),
      });
      if (t == null || t.isEmpty) {
        throw const CaptureException(code: 'attestation_unavailable', message: 'Device verification returned no token.');
      }
      return t;
    } on PlatformException catch (e) {
      throw CaptureException(code: 'attestation_unavailable', message: 'Device verification failed: ${e.message}');
    }
  }
}

/// Matches the server's development-only verifier. Debug builds only; it proves nothing.
class DevAttestationProvider implements AttestationProvider {
  DevAttestationProvider() {
    assert(kDebugMode, 'DevAttestationProvider must never ship in a release build');
  }

  @override
  Future<String> token({required String nonce, required String sensorHash}) async =>
      'dev-attestation:${bindingHex(nonce, sensorHash)}';
}
