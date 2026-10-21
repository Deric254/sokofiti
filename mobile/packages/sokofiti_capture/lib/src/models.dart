import 'dart:typed_data';

/// A photo taken live by the camera, with the instant it was taken.
class CapturedPhoto {
  const CapturedPhoto({required this.jpeg, required this.takenAt});

  final Uint8List jpeg;
  final DateTime takenAt;
}

/// A GPS fix. [accuracyM] is horizontal accuracy in metres.
class LocationFix {
  const LocationFix({required this.lat, required this.lng, required this.accuracyM});

  final double lat;
  final double lng;
  final double accuracyM;
}

class CaptureNonce {
  const CaptureNonce({required this.nonce, required this.expiresAt});

  final String nonce;
  final DateTime expiresAt;
}

class UploadedCapture {
  const UploadedCapture({required this.id, required this.status, required this.width, required this.height});

  final String id;
  final String status;
  final int width;
  final int height;
}

/// A failed capture. [code] matches the server's error codes (docs/CAPTURE_PROTOCOL.md),
/// plus the client-side codes `gps_inaccurate`, `attestation_unavailable` and `network`.
class CaptureException implements Exception {
  const CaptureException({required this.code, required this.message, this.status = 0});

  final String code;
  final String message;
  final int status;

  /// True when the nonce was consumed or is no longer valid: start over from a new nonce.
  bool get needsNewNonce {
    const clientSide = <String>{'attestation_unavailable', 'gps_inaccurate'};
    return clientSide.contains(code) ||
        code == 'invalid_nonce' ||
        code == 'attestation_failed' ||
        status == 409 || // duplicate photo
        status == 422 || // photo rejected
        status == 503; // transient: retry with a new nonce
  }

  @override
  String toString() => 'CaptureException($code, $status): $message';
}
