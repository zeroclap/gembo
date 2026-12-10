"""What the backup script talks to, for test.sh: the metadata server's token
and the upload of Cloud Storage. Objects are written to the directory given."""

import json
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse

BUCKET_DIR = sys.argv[1]
TOKEN = "test-token"


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"  # answers curl's Expect: 100-continue

    def reply(self, status, body):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.send_header("Connection", "close")
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if (
            self.path == "/computeMetadata/v1/instance/service-accounts/default/token"
            and self.headers.get("Metadata-Flavor") == "Google"
        ):
            self.reply(200, {"access_token": TOKEN, "expires_in": 3600, "token_type": "Bearer"})
        else:
            self.reply(404, {"error": "not found"})

    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"]))
        url = urlparse(self.path)
        query = parse_qs(url.query)
        if url.path != "/upload/storage/v1/b/test-backups/o" or query.get("uploadType") != ["media"]:
            return self.reply(404, {"error": "no such bucket"})
        if self.headers.get("Authorization") != "Bearer " + TOKEN:
            return self.reply(401, {"error": "unauthorized"})
        name = os.path.basename(query["name"][0])
        try:
            # "x" refuses an object that exists, as ifGenerationMatch=0 does.
            with open(os.path.join(BUCKET_DIR, name), "xb") as f:
                f.write(body)
        except FileExistsError:
            return self.reply(412, {"error": "object exists"})
        self.reply(200, {"bucket": "test-backups", "name": name, "size": str(len(body))})


ThreadingHTTPServer(("0.0.0.0", 8000), Handler).serve_forever()
