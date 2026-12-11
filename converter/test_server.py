"""Protocol/admission regression; standard library only, no native decoding."""
import http.client
import importlib.util
import io
from pathlib import Path
import socket
import struct
import sys
import tempfile
import threading
import time
import types
import unittest
from unittest import mock
from xml.etree import ElementTree as std_et
import server


class UnixConnection(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(2)
        self.sock.connect(self.host)


def load_decode_with_stubs(platform_name='linux'):
    calls = {
        'rlimits': [], 'rawpy_reads': [], 'profile_inputs': [],
        'putalpha': [], 'cairo_bytes': [], 'saved': [], 'transposes': [],
    }
    bands_by_mode = {
        'RGBa': ('R', 'G', 'B', 'a'),
        'La': ('L', 'a'),
        'RGBX': ('R', 'G', 'B', 'X'),
        '1': ('1',),
        'I;16': ('I;16',),
        'I;16L': ('I;16L',),
        'I;16B': ('I;16B',),
        'LA': ('L', 'A'),
        'PA': ('P', 'A'),
        'Pa': ('P', 'a'),
        'RGBA': ('R', 'G', 'B', 'A'),
        'CMYK': ('C', 'M', 'Y', 'K'),
        'LAB': ('L', 'A', 'B'),
        'L': ('L',),
        'P': ('P',),
        'RGB': ('R', 'G', 'B'),
    }

    class FakeImageObj:
        def __init__(self, fmt='PNG', mode='RGB', size=(40, 30), info=None, exif=None, tag_v2=None, n_frames=1):
            self.format = fmt
            self.mode = mode
            self.size = size
            self.info = dict(info or {})
            self._exif = dict(exif or {})
            self.tag_v2 = dict(tag_v2 or {})
            self.n_frames = n_frames
            self.verified = False
            self.seeked = []
            self.loaded = 0
            self.thumbnails = []
            self.conversions = []
            self.saved = []
            self.has_transparency_data = 'transparency' in self.info

        def getexif(self):
            return self._exif

        def verify(self):
            self.verified = True

        def seek(self, frame):
            self.seeked.append(frame)

        def load(self):
            self.loaded += 1

        def convert(self, mode):
            self.conversions.append(mode)
            info = dict(self.info)
            info.pop('transparency', None)
            return FakeImageObj(
                fmt=self.format, mode=mode, size=self.size, info=info,
                exif=self._exif, tag_v2=self.tag_v2, n_frames=self.n_frames,
            )

        def thumbnail(self, max_size, resample=None):
            self.thumbnails.append((max_size, resample, self.mode))
            w, h = self.size
            scale = min(1.0, max_size[0] / max(w, h))
            if scale < 1.0:
                self.size = (max(1, int(w * scale)), max(1, int(h * scale)))

        def getbands(self):
            return bands_by_mode.get(self.mode, (self.mode,))

        def getchannel(self, name):
            return ('alpha', self.size)

        def putalpha(self, alpha):
            calls['putalpha'].append((self.mode, alpha))
            self.mode = self.mode + 'A'

        def save(self, output, format=None, optimize=None):
            entry = (output, format, optimize, self.mode, dict(self.info))
            self.saved.append(entry)
            calls['saved'].append(entry)
            Path(output).write_bytes(b'PNGDATA')

    class FakeTiffImageObj(FakeImageObj):
        """Simulates Pillow 13.0.0 TiffImageFile._setup() and load_end()."""

        def __init__(self, raw_size=(400, 300), orientation=6, mode='RGB', info=None):
            self._raw_size = raw_size
            self._orientation = orientation
            super().__init__(fmt='TIFF', mode=mode, size=raw_size, info=info)
            self._setup()

        def _setup(self):
            w, h = self._raw_size
            self.size = (h, w) if self._orientation in (5, 6, 7, 8) else (w, h)
            if self._orientation is not None:
                self.tag_v2 = {274: self._orientation}
                self._exif = {274: self._orientation}
            else:
                self.tag_v2 = {}
                self._exif = {}

        def seek(self, frame):
            super().seek(frame)
            self._setup()

        def load(self):
            super().load()
            if 274 in self.tag_v2:
                orient = self.tag_v2.pop(274)
                self._exif.pop(274, None)
                if orient != 1:
                    calls['transposes'].append(('tiff_load_end', orient))

    class DecompressionBombError(Exception):
        pass

    class DecompressionBombWarning(Warning):
        pass

    class Resampling:
        LANCZOS = 'LANCZOS'

    next_image = [FakeImageObj()]

    pil_image_mod = types.ModuleType('PIL.Image')
    pil_image_mod.MAX_IMAGE_PIXELS = 0
    pil_image_mod.DecompressionBombError = DecompressionBombError
    pil_image_mod.DecompressionBombWarning = DecompressionBombWarning
    pil_image_mod.Resampling = Resampling
    pil_image_mod.open = lambda path: next_image[0]
    pil_image_mod.fromarray = lambda rgb: FakeImageObj(fmt='RAW', mode='RGB', size=(rgb[1], rgb[0]))

    def exif_transpose(img):
        orient = img.getexif().get(274)
        if orient in (2, 3, 4, 5, 6, 7, 8):
            img.load()
            calls['transposes'].append(('ImageOps.exif_transpose', orient))
            w, h = img.size
            new_size = (h, w) if orient in (5, 6, 7, 8) else (w, h)
            return FakeImageObj(
                fmt=img.format, mode=img.mode, size=new_size, info=img.info,
                exif={}, tag_v2=img.tag_v2, n_frames=img.n_frames,
            )
        return img

    pil_ops_mod = types.ModuleType('PIL.ImageOps')
    pil_ops_mod.exif_transpose = exif_transpose

    class FakeCmsProfile:
        def __init__(self, stream):
            raw = stream.read()
            space = 'GRAY' if b'gray' in raw.lower() else ('CMYK' if b'cmyk' in raw.lower() else 'RGB')
            self.profile = types.SimpleNamespace(xcolor_space=space)

    pil_cms_mod = types.ModuleType('PIL.ImageCms')
    pil_cms_mod.ImageCmsProfile = FakeCmsProfile
    pil_cms_mod.createProfile = lambda name: types.SimpleNamespace(name=name)

    def profile_to_profile(img, src, dst, outputMode='RGB'):
        calls['profile_inputs'].append((img.mode, src.profile.xcolor_space, outputMode))
        return FakeImageObj(fmt=img.format, mode=outputMode, size=img.size, info=img.info)

    pil_cms_mod.profileToProfile = profile_to_profile

    pil_mod = types.ModuleType('PIL')
    pil_mod.Image = pil_image_mod
    pil_mod.ImageOps = pil_ops_mod
    pil_mod.ImageCms = pil_cms_mod

    def defused_fromstring(data, forbid_dtd=False, forbid_entities=False, forbid_external=False):
        if forbid_dtd and b'<!DOCTYPE' in data:
            raise ValueError('DTD forbidden')
        if forbid_entities and b'<!ENTITY' in data:
            raise ValueError('ENTITY forbidden')
        return std_et.fromstring(data)

    defused_et_mod = types.ModuleType('defusedxml.ElementTree')
    defused_et_mod.fromstring = defused_fromstring
    defused_mod = types.ModuleType('defusedxml')
    defused_mod.ElementTree = defused_et_mod

    class FakeRawHandle:
        def __init__(self, width=64, height=48):
            self.sizes = types.SimpleNamespace(raw_width=width, raw_height=height, width=width, height=height)

        def __enter__(self):
            return self

        def __exit__(self, *args):
            return False

        def close(self):
            pass

        def postprocess(self, **kwargs):
            return (self.sizes.height, self.sizes.width)

    rawpy_mod = types.ModuleType('rawpy')
    rawpy_mod.ColorSpace = types.SimpleNamespace(sRGB='sRGB')

    def fake_imread(path):
        calls['rawpy_reads'].append(Path(path).read_bytes()[:16])
        return FakeRawHandle()

    rawpy_mod.imread = fake_imread

    cairo_parser = types.ModuleType('cairosvg.parser')

    def fake_tree(bytestring=b'', **kwargs):
        calls['cairo_bytes'].append(bytestring)
        return bytestring

    cairo_parser.Tree = fake_tree
    cairo_surface = types.ModuleType('cairosvg.surface')

    class FakePNGSurface:
        def __init__(self, tree, buffer, dpi, output_width=1, output_height=1):
            self.buffer = buffer
            self.size = (output_width, output_height)

        def finish(self):
            self.buffer.write(b'PNG')

    cairo_surface.PNGSurface = FakePNGSurface
    cairo_mod = types.ModuleType('cairosvg')
    cairo_mod.parser = cairo_parser
    cairo_mod.surface = cairo_surface

    stubs = {
        'PIL': pil_mod,
        'PIL.Image': pil_image_mod,
        'PIL.ImageOps': pil_ops_mod,
        'PIL.ImageCms': pil_cms_mod,
        'defusedxml': defused_mod,
        'defusedxml.ElementTree': defused_et_mod,
        'rawpy': rawpy_mod,
        'cairosvg': cairo_mod,
        'cairosvg.parser': cairo_parser,
        'cairosvg.surface': cairo_surface,
    }

    decode_path = Path(__file__).with_name('decode.py')
    spec = importlib.util.spec_from_file_location('decode_under_test', decode_path)
    mod = importlib.util.module_from_spec(spec)
    with mock.patch.dict(sys.modules, stubs), \
         mock.patch('sys.platform', platform_name), \
         mock.patch('resource.setrlimit', side_effect=lambda res, lim: calls['rlimits'].append((res, lim))):
        spec.loader.exec_module(mod)
    return mod, stubs, FakeImageObj, FakeTiffImageObj, next_image, calls


def build_ifd_tiff(entries, order='<'):
    magic = b'II*\x00' if order == '<' else b'MM\x00*'
    header = magic + struct.pack(order + 'I', 8)
    count = struct.pack(order + 'H', len(entries))
    body = b''.join(struct.pack(order + 'HHI', tag, kind, num) + val for tag, kind, num, val in entries)
    return header + count + body + b'\x00' * 4


class AdmissionTests(unittest.TestCase):
    def test_busy_request_is_not_queued_behind_decoder(self):
        started, release = threading.Event(), threading.Event()
        class Blocking(server.Handler):
            def process(self):
                started.set()
                release.wait(5)
                self.send_response(200)
                self.send_header('Content-Length', '0')
                self.end_headers()
        with tempfile.TemporaryDirectory() as tmp:
            path = str(Path(tmp) / 's')
            with server.Server(path, Blocking) as service:
                thread = threading.Thread(target=service.serve_forever)
                thread.start()
                first, second = UnixConnection(path), UnixConnection(path)
                try:
                    first.request('POST', '/inspect', b'x')
                    self.assertTrue(started.wait(2))
                    second.request('POST', '/convert', b'x')
                    response = second.getresponse()
                    self.assertEqual(response.status, 503)
                    self.assertEqual(response.getheader('X-Media-Busy'), '1')
                    release.set()
                    self.assertEqual(first.getresponse().status, 200)
                finally:
                    release.set()
                    first.close()
                    second.close()
                    service.shutdown()
                    thread.join()

    def test_post_header_oserror_does_not_send_400(self):
        error_calls = []

        class PostHeaderFailure(server.Handler):
            def send_error(self, code, message=None, explain=None):
                error_calls.append(code)
                super().send_error(code, message, explain)

            def process(self):
                if self.path == '/ok':
                    self.send_response(200)
                    self.send_header('Content-Length', '2')
                    self.end_headers()
                    self.wfile.write(b'ok')
                    return
                self.send_response(200)
                self.send_header('Content-Length', '10')
                self.end_headers()
                self.wfile.write(b'12345')
                self.wfile.flush()
                raise BrokenPipeError('peer closed mid-body')

        with tempfile.TemporaryDirectory() as tmp:
            path = str(Path(tmp) / 's')
            with server.Server(path, PostHeaderFailure) as service:
                thread = threading.Thread(target=service.serve_forever)
                thread.start()
                sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
                followup = UnixConnection(path)
                try:
                    sock.settimeout(2)
                    sock.connect(path)
                    sock.sendall(b'POST /fail HTTP/1.0\r\nContent-Length: 0\r\n\r\n')
                    raw = b''
                    while True:
                        chunk = sock.recv(4096)
                        if not chunk:
                            break
                        raw += chunk
                    self.assertTrue(raw.startswith(b'HTTP/1.0 200'), raw)
                    self.assertNotIn(b' 400 ', raw)
                    self.assertEqual(error_calls, [])
                    followup.request('POST', '/ok', b'')
                    resp = followup.getresponse()
                    self.assertEqual(resp.status, 200)
                    self.assertEqual(resp.read(), b'ok')
                finally:
                    sock.close()
                    followup.close()
                    service.shutdown()
                    thread.join()

    def test_body_read_monotonic_deadline_rejects_slow_trickle(self):
        class FollowupOk(server.Handler):
            def process(self):
                if self.path == '/ok':
                    self.send_response(200)
                    self.send_header('Content-Length', '2')
                    self.end_headers()
                    self.wfile.write(b'ok')
                    return
                super().process()

        with tempfile.TemporaryDirectory() as tmp:
            path = str(Path(tmp) / 's')
            with mock.patch.object(FollowupOk, 'body_timeout', 0.25):
                with server.Server(path, FollowupOk) as service:
                    thread = threading.Thread(target=service.serve_forever)
                    thread.start()
                    sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
                    followup = UnixConnection(path)
                    try:
                        sock.settimeout(2)
                        sock.connect(path)
                        sock.sendall(
                            b'POST /inspect HTTP/1.1\r\nHost: localhost\r\n'
                            b'Content-Length: 100\r\nX-Format: svg\r\n'
                            b'X-Max-Pixels: 1000\r\nX-Max-Dimension: 100\r\n\r\n'
                        )
                        started = time.monotonic()
                        try:
                            for _ in range(20):
                                sock.sendall(b'x')
                                time.sleep(0.06)
                        except OSError:
                            pass
                        raw = b''
                        while True:
                            try:
                                chunk = sock.recv(4096)
                            except OSError:
                                break
                            if not chunk:
                                break
                            raw += chunk
                        elapsed = time.monotonic() - started
                        self.assertLess(elapsed, 1.5)
                        self.assertIn(b'400', raw.splitlines()[0])
                        followup.request('POST', '/ok', b'')
                        resp = followup.getresponse()
                        self.assertEqual(resp.status, 200)
                        self.assertEqual(resp.read(), b'ok')
                    finally:
                        sock.close()
                        followup.close()
                        service.shutdown()
                        thread.join()


class DecodeUnitTests(unittest.TestCase):
    def test_decode_rlimit_as_below_container_limit(self):
        import resource
        _, _, _, _, _, calls = load_decode_with_stubs(platform_name='linux')
        as_limits = [lim for res, lim in calls['rlimits'] if res == resource.RLIMIT_AS]
        self.assertEqual(as_limits, [(1280 << 20, 1280 << 20)])
        self.assertLess(as_limits[0][0], 1536 << 20)

    def test_icc_pixel_mode_conversions_and_alpha(self):
        mod, stubs, FakeImageObj, _, next_image, calls = load_decode_with_stubs()
        with tempfile.TemporaryDirectory() as tmp:
            out = str(Path(tmp) / 'out.png')

            # 1. Palette with transparency + RGB ICC: convert to RGBA BEFORE thumbnail, RGB before profileToProfile, then putalpha.
            calls['profile_inputs'].clear()
            calls['putalpha'].clear()
            calls['saved'].clear()
            p_trans = FakeImageObj(fmt='TIFF', mode='P', size=(4000, 2000), info={'transparency': 0, 'icc_profile': b'rgb-icc'})
            next_image[0] = p_trans
            with mock.patch.dict(sys.modules, stubs):
                mod.decode('convert', 'in.tif', 'tiff', out, 50000000, 12000)
            self.assertEqual(p_trans.conversions, ['RGBA'])
            self.assertEqual(p_trans.thumbnails, [])
            self.assertEqual(calls['profile_inputs'], [('RGB', 'RGB', 'RGB')])
            self.assertEqual(calls['putalpha'], [('RGB', ('alpha', (2048, 1024)))])
            self.assertEqual(calls['saved'][-1][3], 'RGBA')

            # 2. Opaque palette without ICC: converted to RGB before thumbnail.
            p_opaque = FakeImageObj(fmt='BMP', mode='P', size=(100, 50))
            next_image[0] = p_opaque
            with mock.patch.dict(sys.modules, stubs):
                mod.decode('convert', 'in.bmp', 'bmp', out, 50000000, 12000)
            self.assertEqual(p_opaque.conversions, ['RGB'])

            # 3. 1-bit without transparency or ICC -> converted to L before thumbnail, then RGB.
            one_bit = FakeImageObj(fmt='TIFF', mode='1', size=(100, 50))
            next_image[0] = one_bit
            with mock.patch.dict(sys.modules, stubs):
                mod.decode('convert', 'in.tif', 'tiff', out, 50000000, 12000)
            self.assertEqual(one_bit.conversions, ['L'])

            # 3b. PA with ICC -> converted to RGBA before thumbnail, alpha preserved.
            calls['profile_inputs'].clear()
            calls['putalpha'].clear()
            pa_img = FakeImageObj(fmt='TIFF', mode='PA', size=(100, 50), info={'icc_profile': b'rgb-icc'})
            next_image[0] = pa_img
            with mock.patch.dict(sys.modules, stubs):
                mod.decode('convert', 'in.tif', 'tiff', out, 50000000, 12000)
            self.assertEqual(pa_img.conversions, ['RGBA'])
            self.assertEqual(calls['profile_inputs'], [('RGB', 'RGB', 'RGB')])
            self.assertEqual(calls['putalpha'], [('RGB', ('alpha', (100, 50)))])

            # 3c. 1-bit with transparency -> converted to RGBA before thumbnail.
            one_trans = FakeImageObj(fmt='TIFF', mode='1', size=(100, 50), info={'transparency': 0})
            next_image[0] = one_trans
            with mock.patch.dict(sys.modules, stubs):
                mod.decode('convert', 'in.tif', 'tiff', out, 50000000, 12000)
            self.assertEqual(one_trans.conversions, ['RGBA'])

            # 4. LA with GRAY ICC -> converted to L before profileToProfile, preserving alpha.
            calls['profile_inputs'].clear()
            calls['putalpha'].clear()
            la_gray = FakeImageObj(fmt='TIFF', mode='LA', size=(100, 50), info={'icc_profile': b'gray-icc'})
            next_image[0] = la_gray
            with mock.patch.dict(sys.modules, stubs):
                mod.decode('convert', 'in.tif', 'tiff', out, 50000000, 12000)
            self.assertEqual(calls['profile_inputs'], [('L', 'GRAY', 'RGB')])
            self.assertEqual(calls['putalpha'], [('RGB', ('alpha', (100, 50)))])

            # 4b. Premultiplied RGBa and La (both with and without ICC) preserve alpha as RGBA.
            for mode_name, icc_bytes, expected_profile_input in [
                ('RGBa', b'rgb-icc', ('RGB', 'RGB', 'RGB')),
                ('RGBa', None, None),
                ('La', b'gray-icc', ('L', 'GRAY', 'RGB')),
                ('La', None, None),
            ]:
                calls['profile_inputs'].clear()
                calls['putalpha'].clear()
                calls['saved'].clear()
                info = {'icc_profile': icc_bytes} if icc_bytes is not None else {}
                prem_img = FakeImageObj(fmt='TIFF', mode=mode_name, size=(120, 80), info=info)
                next_image[0] = prem_img
                with mock.patch.dict(sys.modules, stubs):
                    mod.decode('convert', 'in.tif', 'tiff', out, 50000000, 12000)
                self.assertEqual(calls['saved'][-1][3], 'RGBA', msg=(mode_name, icc_bytes))
                if icc_bytes is not None:
                    self.assertEqual(calls['profile_inputs'], [expected_profile_input])
                    self.assertEqual(calls['putalpha'], [('RGB', ('alpha', (120, 80)))])
                else:
                    self.assertEqual(calls['profile_inputs'], [])
                    self.assertEqual(calls['putalpha'], [])

            # 5. L with RGB ICC -> upgraded to RGB to match RGB ICC profile.
            calls['profile_inputs'].clear()
            l_rgb = FakeImageObj(fmt='TIFF', mode='L', size=(100, 50), info={'icc_profile': b'rgb-icc'})
            next_image[0] = l_rgb
            with mock.patch.dict(sys.modules, stubs):
                mod.decode('convert', 'in.tif', 'tiff', out, 50000000, 12000)
            self.assertEqual(calls['profile_inputs'], [('RGB', 'RGB', 'RGB')])

            # 6. CMYK with CMYK ICC -> kept as CMYK into profileToProfile.
            calls['profile_inputs'].clear()
            cmyk = FakeImageObj(fmt='TIFF', mode='CMYK', size=(100, 50), info={'icc_profile': b'cmyk-icc'})
            next_image[0] = cmyk
            with mock.patch.dict(sys.modules, stubs):
                mod.decode('convert', 'in.tif', 'tiff', out, 50000000, 12000)
            self.assertEqual(calls['profile_inputs'], [('CMYK', 'CMYK', 'RGB')])

            # 7. LAB with LAB/RGB ICC does not treat opponent channel 'A' as alpha.
            calls['profile_inputs'].clear()
            calls['putalpha'].clear()
            calls['saved'].clear()
            lab_img = FakeImageObj(fmt='TIFF', mode='LAB', size=(100, 50))
            next_image[0] = lab_img
            with mock.patch.dict(sys.modules, stubs):
                mod.decode('convert', 'in.tif', 'tiff', out, 50000000, 12000)
            self.assertEqual(calls['saved'][-1][3], 'RGB')
            self.assertEqual(calls['putalpha'], [])

    def test_exif_orientation_parity_inspect_and_convert(self):
        mod, stubs, FakeImageObj, FakeTiffImageObj, next_image, calls = load_decode_with_stubs()
        with tempfile.TemporaryDirectory() as tmp:
            out = str(Path(tmp) / 'out.png')
            img = FakeImageObj(fmt='AVIF', mode='RGB', size=(400, 300), exif={274: 6})
            next_image[0] = img
            with mock.patch.dict(sys.modules, stubs):
                inspected = mod.decode('inspect', 'in.avif', 'avif', out, 50000000, 12000)
            self.assertEqual(inspected, {'format': 'avif', 'width': 300, 'height': 400})
            self.assertTrue(img.verified)

            calls['transposes'].clear()
            img2 = FakeImageObj(fmt='AVIF', mode='RGB', size=(400, 300), exif={274: 6})
            next_image[0] = img2
            with mock.patch.dict(sys.modules, stubs):
                converted = mod.decode('convert', 'in.avif', 'avif', out, 50000000, 12000)
            self.assertEqual(converted, {'format': 'avif', 'width': 300, 'height': 400})
            self.assertEqual(img2.seeked, [0])
            self.assertEqual(calls['transposes'], [('ImageOps.exif_transpose', 6)])

            # Pillow 13.0.0 TiffImagePlugin: _setup() swaps size at open/seek(0); load() transposes once and clears tag 274.
            tiff_inspect_img = FakeTiffImageObj(raw_size=(400, 300), orientation=6)
            next_image[0] = tiff_inspect_img
            with mock.patch.dict(sys.modules, stubs):
                tiff_inspected = mod.decode('inspect', 'in.tif', 'tiff', out, 50000000, 12000)
            self.assertEqual(tiff_inspected, {'format': 'tiff', 'width': 300, 'height': 400})
            self.assertTrue(tiff_inspect_img.verified)

            calls['transposes'].clear()
            tiff_convert_img = FakeTiffImageObj(raw_size=(400, 300), orientation=6)
            next_image[0] = tiff_convert_img
            with mock.patch.dict(sys.modules, stubs):
                tiff_converted = mod.decode('convert', 'in.tif', 'tiff', out, 50000000, 12000)
            self.assertEqual(tiff_converted, {'format': 'tiff', 'width': 300, 'height': 400})
            self.assertEqual(tiff_convert_img.seeked, [0])
            self.assertEqual(len(calls['transposes']), 1)
            self.assertEqual(calls['transposes'], [('tiff_load_end', 6)])

            # Orientation=3 (180 degrees) must also transpose once, not cancel out.
            calls['transposes'].clear()
            tiff_rot180_img = FakeTiffImageObj(raw_size=(400, 300), orientation=3)
            next_image[0] = tiff_rot180_img
            with mock.patch.dict(sys.modules, stubs):
                tiff_rot180_inspected = mod.decode('inspect', 'in.tif', 'tiff', out, 50000000, 12000)
                tiff_rot180_converted = mod.decode('convert', 'in.tif', 'tiff', out, 50000000, 12000)
            self.assertEqual(tiff_rot180_inspected, {'format': 'tiff', 'width': 400, 'height': 300})
            self.assertEqual(tiff_rot180_converted, {'format': 'tiff', 'width': 400, 'height': 300})
            self.assertEqual(calls['transposes'], [('tiff_load_end', 3)])

            # SVG keeps unscaled dimensions in both inspect and convert.
            svg_path = Path(tmp) / 'big.svg'
            svg_path.write_bytes(b'<svg xmlns="http://www.w3.org/2000/svg" width="4000" height="3000"><rect width="10" height="10"/></svg>')
            next_image[0] = FakeImageObj(fmt='PNG', mode='RGBA', size=(2048, 1536))
            with mock.patch.dict(sys.modules, stubs):
                svg_inspect = mod.decode('inspect', str(svg_path), 'svg', out, 50000000, 12000)
                svg_convert = mod.decode('convert', str(svg_path), 'svg', out, 50000000, 12000)
            self.assertEqual(svg_inspect, {'format': 'svg', 'width': 4000, 'height': 3000})
            self.assertEqual(svg_convert, {'format': 'svg', 'width': 4000, 'height': 3000})

    def test_svg_unconditional_reserialization(self):
        mod, stubs, _, _, _, _ = load_decode_with_stubs()
        with tempfile.TemporaryDirectory() as tmp:
            svg_path = Path(tmp) / 'pi.svg'
            svg_path.write_bytes(
                b'<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10">'
                b'<?xml-stylesheet type="text/xsl" href="http://evil.test/x.xsl"?>'
                b'<!-- secret-comment -->'
                b'<rect width="10" height="10" fill="red"/>'
                b'</svg>'
            )
            with mock.patch.dict(sys.modules, stubs):
                data, width, height = mod.svg_document(str(svg_path), 50000000, 12000)
            self.assertEqual((width, height), (10, 10))
            self.assertNotIn(b'xml-stylesheet', data)
            self.assertNotIn(b'secret-comment', data)
            self.assertIn(b'rect', data)

    def test_open_raw_ifd0_duplicates_and_raw_magic(self):
        mod, stubs, _, _, _, calls = load_decode_with_stubs()
        with tempfile.TemporaryDirectory() as tmp:
            tmp_dir = Path(tmp)

            # Valid DNG vs duplicate DNGVersion tag (50706).
            dng_ok = tmp_dir / 'ok.dng'
            dng_ok.write_bytes(build_ifd_tiff([(50706, 1, 4, b'\x01\x04\x00\x00')]))
            dng_dup = tmp_dir / 'dup.dng'
            dng_dup.write_bytes(build_ifd_tiff([
                (50706, 1, 4, b'\x01\x04\x00\x00'),
                (50706, 1, 4, b'\x00\x00\x00\x00'),
            ]))
            dng_dup2 = tmp_dir / 'dup2.dng'
            dng_dup2.write_bytes(build_ifd_tiff([
                (50706, 1, 4, b'\x00\x00\x00\x00'),
                (50706, 1, 4, b'\x01\x04\x00\x00'),
            ]))

            # Valid NEF vs duplicate Make tag (271) vs OOB Make offset.
            nef_ok = tmp_dir / 'ok.nef'
            base = build_ifd_tiff([(271, 2, 6, struct.pack('<I', 26))])
            nef_ok.write_bytes(base + b'NIKON\x00')
            nef_dup = tmp_dir / 'dup.nef'
            base_dup = build_ifd_tiff([
                (271, 2, 6, struct.pack('<I', 38)),
                (271, 2, 6, struct.pack('<I', 44)),
            ])
            nef_dup.write_bytes(base_dup + b'OTHER\x00NIKON\x00')
            nef_oob = tmp_dir / 'oob.nef'
            nef_oob.write_bytes(build_ifd_tiff([(271, 2, 6, struct.pack('<I', 9999))]))

            # CR2 header checks.
            cr2_ok = tmp_dir / 'ok.cr2'
            cr2_ok.write_bytes(b'II*\x00\x10\x00\x00\x00CR\x02\x00\x00\x00\x00\x00')
            cr2_bad_tiff = tmp_dir / 'bad.cr2'
            cr2_bad_tiff.write_bytes(b'XXXX\x10\x00\x00\x00CR\x02\x00\x00\x00\x00\x00')

            # Generic raw magic checks (including make_fixtures.py test.raw II*\x00).
            raw_short = tmp_dir / 'short.raw'
            raw_short.write_bytes(b'II*\x00')
            raw_text = tmp_dir / 'text.raw'
            raw_text.write_bytes(b'not an image at all')
            raw_png = tmp_dir / 'png.raw'
            raw_png.write_bytes(b'\x89PNG\r\n\x1a\n' + b'\x00' * 16)
            raw_ok = tmp_dir / 'ok.raw'
            raw_ok.write_bytes(b'II*\x00' + b'\x00' * 16)

            with mock.patch.dict(sys.modules, stubs):
                with mod.open_raw(str(dng_ok), 'dng', 50000000, 12000):
                    pass
                with mod.open_raw(str(nef_ok), 'nef', 50000000, 12000):
                    pass
                with mod.open_raw(str(cr2_ok), 'cr2', 50000000, 12000):
                    pass
                for bad_path, fmt in [
                    (dng_dup, 'dng'), (dng_dup2, 'dng'),
                    (nef_dup, 'nef'), (nef_oob, 'nef'),
                    (cr2_bad_tiff, 'cr2'),
                ]:
                    with self.assertRaises(ValueError, msg=str(bad_path)):
                        mod.open_raw(str(bad_path), fmt, 50000000, 12000)

                calls['rawpy_reads'].clear()
                for bad_raw in (raw_short, raw_text, raw_png):
                    with self.assertRaises(ValueError, msg=str(bad_raw)):
                        mod.open_raw(str(bad_raw), 'raw', 50000000, 12000)
                self.assertEqual(calls['rawpy_reads'], [])

                with mod.open_raw(str(raw_ok), 'raw', 50000000, 12000):
                    pass
                self.assertEqual(len(calls['rawpy_reads']), 1)


if __name__ == '__main__':
    unittest.main()
