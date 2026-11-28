import 'attestation.dart';
import 'capture_client.dart';
import 'models.dart';
import 'proof.dart';

/// Supplies a GPS fix (the app wires this to geolocator; tests use a fake).
typedef LocationSource = Future<LocationFix> Function();

/// Opens the live camera and returns the photo. The only implementation in this package is the
/// camera screen; there is deliberately no way to pass a file in.
typedef PhotoSource = Future<CapturedPhoto> Function();

/// The whole capture, in the order the server requires:
/// nonce -> (camera opens) -> photo + GPS -> hash -> attestation -> upload.
class CaptureFlow {
  CaptureFlow({
    required this.client,
    required this.takePhoto,
    required this.locate,
    required this.attestation,
    this.maxAccuracyM = 100,
  });

  final CaptureClient client;
  final PhotoSource takePhoto;
  final LocationSource locate;
  final AttestationProvider attestation;
  final double maxAccuracyM;

  /// Throws [CaptureException]. When `needsNewNonce` is true, calling [run] again starts cleanly.
  Future<UploadedCapture> run() async {
    final nonce = await client.requestNonce(); // the camera must not open before this succeeds
    final photo = await takePhoto();
    final fix = await locate();
    if (fix.accuracyM <= 0 || fix.accuracyM > maxAccuracyM) {
      throw CaptureException(
        code: 'gps_inaccurate',
        message: 'GPS is not accurate enough (${fix.accuracyM.round()} m). Move near a window or outside and retry.',
      );
    }
    final hash = sensorHash(photo.jpeg);
    final token = await attestation.token(nonce: nonce.nonce, sensorHash: hash);
    return client.upload(
      nonce: nonce.nonce,
      jpeg: photo.jpeg,
      sensorHash: hash,
      attestationToken: token,
      takenAt: photo.takenAt,
      fix: fix,
    );
  }
}
