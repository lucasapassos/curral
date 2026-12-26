"""Print Curral query events as JSON lines. See docs/logging.md."""
import base64
import http.client
import json
import os
import sys
import time
import urllib.error
import urllib.request


class NoRedirect(urllib.request.HTTPRedirectHandler):
    # Never forward credentials to a redirect target.
    def redirect_request(self, *args):
        return None


def listen():
    url = os.getenv("CURRAL_EVENTS_URL", "http://127.0.0.1:8080/v1/events")
    credentials = os.environ["CURRAL_USER"] + ":" + os.environ["CURRAL_PASSWORD"]
    headers = {
        "Authorization": "Basic " + base64.b64encode(credentials.encode()).decode(),
        "Accept": "text/event-stream",
    }
    client = urllib.request.build_opener(NoRedirect())
    while True:
        try:
            with client.open(urllib.request.Request(url, headers=headers)) as response:
                if response.headers.get_content_type() != "text/event-stream":
                    sys.exit("Expected text/event-stream")
                print("Connected", file=sys.stderr)
                cursor = None
                for raw in response:
                    # Curral sends one JSON data line per event and ':' heartbeats.
                    line = raw.decode().rstrip("\r\n")
                    if line.startswith("id: "):
                        cursor = line[4:]
                    elif line.startswith("data: "):
                        print(json.dumps(json.loads(line[6:])), flush=True)
                        if cursor:
                            headers["Last-Event-ID"] = cursor
        except urllib.error.HTTPError as error:
            if error.code < 500:
                sys.exit(f"HTTP {error.code}: check credentials, URL and filters")
            print(error, file=sys.stderr)
        except (OSError, http.client.HTTPException) as error:
            print(error, file=sys.stderr)
        time.sleep(2)


if __name__ == "__main__":
    try:
        listen()
    except KeyboardInterrupt:
        pass
