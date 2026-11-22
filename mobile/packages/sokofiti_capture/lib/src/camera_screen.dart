import 'dart:async';

import 'package:camera/camera.dart';
// Newer Flutter releases deprecate this import in favour of package:material_ui; move to that
// package when it is adopted. Until then the notice must not fail `flutter analyze` in CI.
// ignore: deprecated_member_use
import 'package:flutter/material.dart';
import 'package:geolocator/geolocator.dart';

import 'models.dart';

/// Full-screen live camera. Returns a [CapturedPhoto] via Navigator.pop, or null if dismissed.
/// There is no gallery button and no file picker anywhere in this package.
class CameraCaptureScreen extends StatefulWidget {
  const CameraCaptureScreen({super.key});

  @override
  State<CameraCaptureScreen> createState() => _CameraCaptureScreenState();
}

class _CameraCaptureScreenState extends State<CameraCaptureScreen> {
  CameraController? _controller;
  String? _error;
  bool _busy = false;

  @override
  void initState() {
    super.initState();
    unawaited(_start());
  }

  Future<void> _start() async {
    try {
      final cameras = await availableCameras();
      final back = cameras.where((c) => c.lensDirection == CameraLensDirection.back);
      final chosen = back.isNotEmpty ? back.first : cameras.first;
      final controller = CameraController(
        chosen,
        ResolutionPreset.high,
        enableAudio: false,
        imageFormatGroup: ImageFormatGroup.jpeg,
      );
      await controller.initialize();
      if (!mounted) {
        await controller.dispose();
        return;
      }
      setState(() => _controller = controller);
    } on CameraException catch (e) {
      if (mounted) setState(() => _error = 'Camera unavailable: ${e.description ?? e.code}');
    } on StateError {
      if (mounted) setState(() => _error = 'No camera found on this device.');
    }
  }

  Future<void> _shoot() async {
    final controller = _controller;
    if (controller == null || _busy) return;
    setState(() => _busy = true);
    try {
      final takenAt = DateTime.now();
      final file = await controller.takePicture();
      final bytes = await file.readAsBytes();
      if (mounted) Navigator.of(context).pop(CapturedPhoto(jpeg: bytes, takenAt: takenAt));
    } on CameraException catch (e) {
      if (mounted) setState(() => _error = 'Could not take the photo: ${e.description ?? e.code}');
    } finally {
      if (mounted) setState(() => _busy = false);
    }
  }

  @override
  void dispose() {
    unawaited(_controller?.dispose());
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final controller = _controller;
    return Scaffold(
      backgroundColor: Colors.black,
      body: SafeArea(
        child: _error != null
            ? Center(child: Text(_error!, style: const TextStyle(color: Colors.white), textAlign: TextAlign.center))
            : controller == null
                ? const Center(child: CircularProgressIndicator())
                : Stack(
                    fit: StackFit.expand,
                    children: <Widget>[
                      CameraPreview(controller),
                      Align(
                        alignment: Alignment.bottomCenter,
                        child: Padding(
                          padding: const EdgeInsets.only(bottom: 32),
                          child: FloatingActionButton.large(
                            onPressed: _busy ? null : _shoot,
                            tooltip: 'Take photo',
                            child: const Icon(Icons.camera_alt),
                          ),
                        ),
                      ),
                    ],
                  ),
      ),
    );
  }
}

/// Current GPS fix via geolocator. Throws [CaptureException] if location is off or denied.
Future<LocationFix> currentLocationFix() async {
  if (!await Geolocator.isLocationServiceEnabled()) {
    throw const CaptureException(code: 'location_off', message: 'Turn on location to take a listing photo.');
  }
  var permission = await Geolocator.checkPermission();
  if (permission == LocationPermission.denied) permission = await Geolocator.requestPermission();
  if (permission == LocationPermission.denied || permission == LocationPermission.deniedForever) {
    throw const CaptureException(code: 'location_denied', message: 'Location permission is required to take a listing photo.');
  }
  final p = await Geolocator.getCurrentPosition(
    locationSettings: const LocationSettings(accuracy: LocationAccuracy.best, timeLimit: Duration(seconds: 15)),
  );
  return LocationFix(lat: p.latitude, lng: p.longitude, accuracyM: p.accuracy);
}
