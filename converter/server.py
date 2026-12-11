"""Credential-free Unix-socket conversion service; one bounded job at a time."""
import http.server
import json
import os
from pathlib import Path
import signal
import socketserver
import subprocess
import sys
import tempfile
import threading
import time

MAX_INPUT = int(os.environ.get('MEDIA_MAX_BYTES', 100 << 20))
MAX_PIXELS = int(os.environ.get('MEDIA_MAX_PIXELS', 50_000_000))
MAX_DIM = int(os.environ.get('MEDIA_MAX_DIMENSION', 12000))
FORMATS = {'avif', 'bmp', 'tiff', 'svg', 'raw', 'nef', 'dng', 'cr2'}
slot = threading.BoundedSemaphore(1)

class Handler(http.server.BaseHTTPRequestHandler):
    body_timeout = 30.0

    def setup(self):
        self.request.settimeout(10)
        super().setup()

    def log_message(self, *args):
        pass

    def send_response(self, code, message=None):
        self._response_started = True
        super().send_response(code, message)

    def do_POST(self):
        self._response_started = False
        self.connection.settimeout(30)
        if not slot.acquire(blocking=False):
            try:
                self.send_response(503)
                self.send_header('X-Media-Busy', '1')
                self.send_header('Content-Length', '0')
                self.end_headers()
            except OSError:
                self.close_connection = True
            return
        try:
            self.process()
        except (OSError, ValueError, OverflowError):
            if self._response_started:
                self.close_connection = True
            else:
                try:
                    self.send_error(400)
                except OSError:
                    self.close_connection = True
        finally:
            slot.release()

    def process(self):
        if self.path not in ('/inspect', '/convert') or self.headers.get('Transfer-Encoding'):
            self.send_error(400)
            return
        size = int(self.headers.get('Content-Length', '-1'))
        fmt = self.headers.get('X-Format', '')
        pixels = min(int(self.headers.get('X-Max-Pixels', '0')), MAX_PIXELS)
        dim = min(int(self.headers.get('X-Max-Dimension', '0')), MAX_DIM)
        if not 0 < size <= MAX_INPUT or fmt not in FORMATS or pixels <= 0 or dim <= 0:
            self.send_error(415)
            return
        with tempfile.TemporaryDirectory(prefix='media-') as tmp:
            source, output, metadata = [Path(tmp) / name for name in ('input', 'output.png', 'metadata.json')]
            deadline = time.monotonic() + self.body_timeout
            read_chunk = getattr(self.rfile, 'read1', self.rfile.read)
            with source.open('wb') as file:
                remaining = size
                while remaining:
                    left = deadline - time.monotonic()
                    if left <= 0:
                        raise TimeoutError('request body deadline exceeded')
                    self.connection.settimeout(left)
                    chunk = read_chunk(min(65536, remaining))
                    if not chunk:
                        raise ValueError('short body')
                    file.write(chunk)
                    remaining -= len(chunk)
            self.connection.settimeout(30)
            with metadata.open('wb') as meta:
                process = subprocess.Popen(
                    [sys.executable, '-I', str(Path(__file__).with_name('decode.py')), self.path[1:], str(source), fmt, str(output), str(pixels), str(dim)],
                    stdin=subprocess.DEVNULL, stdout=meta, stderr=subprocess.DEVNULL,
                    start_new_session=True,
                    env={'PATH': os.environ.get('PATH', '/usr/bin:/bin'), 'HOME': tmp, 'TMPDIR': tmp,
                         'OPENBLAS_NUM_THREADS': '1', 'OMP_NUM_THREADS': '1', 'PYTHONDONTWRITEBYTECODE': '1'},
                )
                try:
                    code = process.wait(timeout=75)
                except subprocess.TimeoutExpired:
                    os.killpg(process.pid, signal.SIGKILL)
                    process.wait()
                    self.send_error(503)
                    return
            if code != 0:
                classified = {16: (415, 'unsupported_feature'), 17: (422, 'svg_complexity'), 18: (413, 'svg_size')}
                if code in classified:
                    status, reason = classified[code]
                    self.send_response(status)
                    self.send_header('X-Media-Error', reason)
                    self.send_header('Content-Length', '0')
                    self.end_headers()
                else:
                    self.send_error(422 if code == 22 else 415 if code == 15 else 503)
                return
            if metadata.stat().st_size > 4096:
                self.send_error(503)
                return
            result = json.loads(metadata.read_text())
            if result.get('format') != fmt:
                self.send_error(415)
                return
            target = metadata if self.path == '/inspect' else output
            length = target.stat().st_size
            if length > 16 << 20:
                self.send_error(422)
                return
            self.send_response(200)
            self.send_header('Content-Type', 'application/json' if self.path == '/inspect' else 'image/png')
            self.send_header('Content-Length', str(length))
            self.end_headers()
            with target.open('rb') as file:
                while chunk := file.read(65536):
                    self.wfile.write(chunk)

class Server(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    # Bound connection handlers too: ThreadingMixIn alone permits thread DoS.
    # One decoder owns slot; other parsed requests get an immediate 503.
    allow_reuse_address = True
    daemon_threads = True

    def __init__(self, *args, **kwargs):
        self.connections = threading.BoundedSemaphore(4)
        super().__init__(*args, **kwargs)

    def process_request(self, request, client_address):
        if not self.connections.acquire(blocking=False):
            self.shutdown_request(request)
            return
        try:
            super().process_request(request, client_address)
        except BaseException:
            self.connections.release()
            raise

    def process_request_thread(self, request, client_address):
        try:
            super().process_request_thread(request, client_address)
        finally:
            self.connections.release()

if __name__ == '__main__':
    socket_path = os.environ.get('MEDIA_SOCKET', '/run/media/decoder.sock')
    Path(socket_path).unlink(missing_ok=True)
    os.umask(0o007)
    with Server(socket_path, Handler) as server:
        os.chmod(socket_path, 0o660)
        server.serve_forever()
