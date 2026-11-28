import 'dart:convert';
import 'dart:typed_data';

import 'package:http/http.dart' as http;
import 'package:http_parser/http_parser.dart';

import 'models.dart';
import 'proof.dart';

/// HTTP client for the two capture endpoints. [accessToken] is called per request so the
/// app can refresh an expired token transparently.
class CaptureClient {
  CaptureClient({required this.baseUrl, required this.accessToken, http.Client? httpClient})
      : _http = httpClient ?? http.Client();

  final String baseUrl;
  final Future<String> Function() accessToken;
  final http.Client _http;

  static const _timeout = Duration(seconds: 30);

  Future<CaptureNonce> requestNonce() async {
    final res = await _send(() async => _http.post(
          Uri.parse('$baseUrl/v1/capture/nonce'),
          headers: await _headers(),
        ));
    final body = _json(res);
    return CaptureNonce(
      nonce: body['nonce'] as String,
      expiresAt: DateTime.parse(body['expires_at'] as String),
    );
  }

  Future<UploadedCapture> upload({
    required String nonce,
    required Uint8List jpeg,
    required String sensorHash,
    required String attestationToken,
    required DateTime takenAt,
    required LocationFix fix,
  }) async {
    final res = await _send(() async {
      final req = http.MultipartRequest('POST', Uri.parse('$baseUrl/v1/listings/upload'))
        ..headers.addAll(await _headers())
        ..fields.addAll(<String, String>{
          'nonce': nonce,
          'attestation_token': attestationToken,
          'sensor_hash': sensorHash,
          'exif_timestamp': rfc3339WithOffset(takenAt),
          'lat': fix.lat.toString(),
          'lng': fix.lng.toString(),
          'accuracy_m': fix.accuracyM.toString(),
        })
        ..files.add(http.MultipartFile.fromBytes('image', jpeg,
            filename: 'capture.jpg', contentType: MediaType('image', 'jpeg')));
      return http.Response.fromStream(await _http.send(req));
    });
    final c = _json(res)['capture'];
    if (c is! Map<String, dynamic>) {
      // 202: accepted but still being recorded.
      return UploadedCapture(id: _json(res)['capture_id'] as String, status: 'pending', width: 0, height: 0);
    }
    return UploadedCapture(
      id: c['id'] as String,
      status: c['status'] as String,
      width: (c['width'] as num).toInt(),
      height: (c['height'] as num).toInt(),
    );
  }

  Future<Map<String, String>> _headers() async => <String, String>{'Authorization': 'Bearer ${await accessToken()}'};

  Future<http.Response> _send(Future<http.Response> Function() call) async {
    final http.Response res;
    try {
      res = await call().timeout(_timeout);
    } on CaptureException {
      rethrow; // e.g. the app could not supply an access token
    } on Exception catch (e) {
      throw CaptureException(code: 'network', message: 'Could not reach SokoFiti: $e');
    }
    if (res.statusCode >= 200 && res.statusCode < 300) return res;
    var code = 'http_${res.statusCode}';
    var message = 'Request failed (${res.statusCode}).';
    try {
      final err = (jsonDecode(res.body) as Map<String, dynamic>)['error'];
      if (err is Map<String, dynamic>) {
        code = (err['code'] as String?) ?? code;
        message = (err['message'] as String?) ?? message;
      }
    } on FormatException {
      // non-JSON error body: keep the generic message
    }
    throw CaptureException(code: code, message: message, status: res.statusCode);
  }

  Map<String, dynamic> _json(http.Response res) => jsonDecode(res.body) as Map<String, dynamic>;
}
