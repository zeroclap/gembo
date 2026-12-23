#!/usr/bin/env python3
"""A stand-in for the metadata server and Secret Manager, for test-startup.sh.

It reads its answers from the JSON file named in FAKE_GCP, on every request, so
that a test can change them between calls:

  {"project": "test-project",
   "attributes": {"gembo-api-port": "8080", ...},
   "secrets": {"gembo-database-url": "postgres://..."}}

A secret that is not in "secrets" answers 404, as one with no version does.
"""
import base64
import json
import os
import re
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, code, body, kind="application/json"):
        data = body.encode()
        self.send_response(code)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        with open(os.environ["FAKE_GCP"]) as f:
            world = json.load(f)
        path = self.path
        if path.startswith("/computeMetadata/v1/"):
            if self.headers.get("Metadata-Flavor") != "Google":
                return self.reply(403, "missing Metadata-Flavor", "text/plain")
            what = path[len("/computeMetadata/v1/"):]
            if what == "project/project-id":
                return self.reply(200, world["project"], "text/plain")
            if what == "instance/service-accounts/default/token":
                return self.reply(200, json.dumps({"access_token": "fake-token"}))
            m = re.fullmatch(r"instance/attributes/(.+)", what)
            if m and m.group(1) in world["attributes"]:
                return self.reply(200, world["attributes"][m.group(1)], "text/plain")
            return self.reply(404, "not found", "text/plain")
        m = re.fullmatch(r"/v1/projects/([^/]+)/secrets/([^/]+)/versions/latest:access", path)
        if m:
            if self.headers.get("Authorization") != "Bearer fake-token":
                return self.reply(401, json.dumps({"error": {"code": 401}}))
            if m.group(1) == world["project"] and m.group(2) in world["secrets"]:
                data = base64.b64encode(world["secrets"][m.group(2)].encode()).decode()
                return self.reply(200, json.dumps({"payload": {"data": data}}))
            return self.reply(404, json.dumps({"error": {"code": 404, "status": "NOT_FOUND"}}))
        return self.reply(404, "not found", "text/plain")


HTTPServer(("127.0.0.1", int(sys.argv[1])), Handler).serve_forever()
