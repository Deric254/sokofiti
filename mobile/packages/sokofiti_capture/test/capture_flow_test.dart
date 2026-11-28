import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:http/testing.dart';
import 'package:sokofiti_capture/sokofiti_capture.dart';

class _FakeAttestation implements AttestationProvider {
  _FakeAttestation(this.log);
  final List<String> log;

  @override
  Future<String> token({required String nonce, required String sensorHash}) async {
    log.add('attest');
    return 'tok:$nonce:$sensorHash';
  }
}

final _jpeg = Uint8List.fromList(<int>[0xFF, 0xD8, 1, 2, 3, 0xFF, 0xD9]);

CaptureFlow _flow(List<String> log, {double accuracy = 12, int uploadStatus = 201, String uploadBody = _created}) {
  final mock = MockClient((http.Request req) async {
    log.add('${req.method} ${req.url.path}');
    expect(req.headers['Authorization'], 'Bearer access-1');
    if (req.url.path == '/v1/capture/nonce') {
      return http.Response(
          jsonEncode(<String, String>{'nonce': 'n-1', 'expires_at': '2026-10-18T09:05:00Z'}), 200);
    }
    if (req.url.path == '/v1/listings/upload') {
      log.add('body:${req.headers['content-type']!.split(';').first}');
      // The multipart body carries raw JPEG bytes, which are not valid UTF-8: Request.body decodes as
      // UTF-8 when there is no charset and throws on them. latin1 maps every byte, so it never fails.
      final body = latin1.decode(req.bodyBytes);
      for (final f in <String>['nonce', 'attestation_token', 'sensor_hash', 'exif_timestamp', 'lat', 'lng', 'accuracy_m']) {
        expect(body.contains('name="$f"'), isTrue, reason: 'missing field $f');
      }
      expect(body.contains('name="image"; filename="capture.jpg"'), isTrue);
      return http.Response(uploadBody, uploadStatus);
    }
    return http.Response('{}', 404);
  });
  return CaptureFlow(
    client: CaptureClient(baseUrl: 'http://api', accessToken: () async => 'access-1', httpClient: mock),
    takePhoto: () async {
      log.add('camera');
      return CapturedPhoto(jpeg: _jpeg, takenAt: DateTime.now());
    },
    locate: () async => LocationFix(lat: -1.2, lng: 36.8, accuracyM: accuracy),
    attestation: _FakeAttestation(log),
  );
}

const _created = '{"capture":{"id":"c-1","status":"accepted","width":800,"height":600}}';

void main() {
  test('the camera opens only after the nonce, and attestation precedes upload', () async {
    final log = <String>[];
    final result = await _flow(log).run();
    expect(log, <String>['POST /v1/capture/nonce', 'camera', 'attest', 'POST /v1/listings/upload', 'body:multipart/form-data']);
    expect(result.id, 'c-1');
    expect(result.width, 800);
  });

  test('poor GPS stops before attestation and upload', () async {
    final log = <String>[];
    await expectLater(
      _flow(log, accuracy: 400).run(),
      throwsA(isA<CaptureException>().having((e) => e.code, 'code', 'gps_inaccurate').having((e) => e.needsNewNonce, 'needsNewNonce', isTrue)),
    );
    expect(log.contains('attest'), isFalse);
    expect(log.any((l) => l.contains('/upload')), isFalse);
  });

  test('server rejection surfaces its code and tells the app to restart', () async {
    final e = await _flow(<String>[], uploadStatus: 422, uploadBody: '{"error":{"code":"stale_photo","message":"too old"}}')
        .run()
        .then<CaptureException?>((_) => null, onError: (Object e) => e as CaptureException);
    expect(e, isNotNull);
    expect(e!.code, 'stale_photo');
    expect(e.message, 'too old');
    expect(e.needsNewNonce, isTrue);
  });

  test('202 pending is returned as a pending capture', () async {
    final r = await _flow(<String>[], uploadStatus: 202, uploadBody: '{"status":"pending","capture_id":"c-9"}').run();
    expect((r.id, r.status), ('c-9', 'pending'));
  });

  test('rate limiting is not treated as a nonce problem', () {
    expect(const CaptureException(code: 'rate_limited', message: 'slow down', status: 429).needsNewNonce, isFalse);
  });

  test('an access-token failure is not disguised as a network error', () async {
    final client = CaptureClient(
      baseUrl: 'http://api',
      accessToken: () async => throw const CaptureException(code: 'unauthorized', message: 'log in', status: 401),
      httpClient: MockClient((_) async => http.Response('{}', 200)),
    );
    await expectLater(client.requestNonce(), throwsA(isA<CaptureException>().having((e) => e.code, 'code', 'unauthorized')));
  });
}
