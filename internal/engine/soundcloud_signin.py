"""Install a scoped transport guard before handing OAuth to scdl or yt-dlp."""

import os
import sys
import urllib.error
import urllib.parse
import urllib.request
import zipimport
from pathlib import Path


def install(token, mode, proof, mismatch_path):
    import yt_dlp
    from yt_dlp.extractor.soundcloud import SoundcloudBaseIE
    from yt_dlp.networking._urllib import RedirectHandler
    from yt_dlp.utils import DownloadError

    allowed = {
        "api.soundcloud.com",
        "api-v2.soundcloud.com",
        "api-auth.soundcloud.com",
    }

    def credential_request(url, data, headers):
        target = urllib.parse.urlsplit(url)
        trusted = target.scheme == "https" and target.netloc in allowed
        embedded = token in urllib.parse.unquote(url) or token in str(data)
        if embedded and not trusted:
            raise ValueError("SoundCloud refused to send sign-in data to an untrusted URL")
        # yt-dlp reuses API headers on thumbnail probes. Drop the
        # credential there while allowing the ordinary unauthenticated probe.
        for key in list(headers):
            if key.lower() == "authorization" and token in headers[key]:
                if trusted:
                    return True
                del headers[key]
        return embedded

    def protect_redirect(handler):
        redirect = handler.redirect_request

        def guarded(self, request, fp, code, message, headers, new_url):
            if credential_request(request.full_url, request.data, request.headers.copy()):
                raise urllib.error.HTTPError(
                    request.full_url, code, "SoundCloud refused a sign-in redirect", headers, fp)
            return redirect(self, request, fp, code, message, headers, new_url)

        handler.redirect_request = guarded

    # urllib and yt-dlp each implement their own redirect handler.
    protect_redirect(urllib.request.HTTPRedirectHandler)
    if RedirectHandler is not urllib.request.HTTPRedirectHandler:
        protect_redirect(RedirectHandler)

    open_request = urllib.request.OpenerDirector.open

    def guarded_open(self, request, *args, **kwargs):
        if isinstance(request, urllib.request.Request):
            headers = dict(request.header_items())
            credential_request(request.full_url, request.data, headers)
            for key, _ in request.header_items():
                if key not in headers:
                    request.remove_header(key)
        else:
            credential_request(request, args[0] if args else kwargs.get("data"), {})
        return open_request(self, request, *args, **kwargs)

    urllib.request.OpenerDirector.open = guarded_open

    try:
        from curl_cffi.requests import Session as CurlSession
    except ImportError:
        pass
    else:
        curl_request = CurlSession.request

        def guarded_curl(self, method, url, **kwargs):
            headers = dict(kwargs.get("headers") or {})
            if credential_request(url, kwargs.get("data") or kwargs.get("json"), headers):
                kwargs["allow_redirects"] = False
            if kwargs.get("headers") is not None:
                kwargs["headers"] = headers
            return curl_request(self, method, url, **kwargs)

        CurlSession.request = guarded_curl

    try:
        from requests import Session as RequestsSession
    except ImportError:
        pass
    else:
        send = RequestsSession.send

        def guarded_send(self, request, **kwargs):
            if credential_request(request.url, request.body, request.headers):
                kwargs["allow_redirects"] = False
            return send(self, request, **kwargs)

        RequestsSession.send = guarded_send

    # yt-dlp can fall back to guest and may suppress the warning. Only
    # the extractor's successful login notification qualifies as proof.
    verify_token = SoundcloudBaseIE._verify_oauth_token
    report_login = SoundcloudBaseIE.report_login

    def verified_login(self, value):
        if os.path.exists(proof):
            os.unlink(proof)
        if value != token:
            raise ValueError("SoundCloud downloader attempted a different sign-in identity")
        return verify_token(self, value)

    def record_login(self):
        with open(proof, "w", encoding="ascii"):
            pass
        return report_login(self)

    SoundcloudBaseIE._verify_oauth_token = verified_login
    SoundcloudBaseIE.report_login = record_login

    if mode == "scdl":
        import scdl.scdl
        read_config = scdl.scdl._get_config

        def private_config(path):
            config = read_config(path)
            config["scdl"]["auth_token"] = token

            # scdl persists a regenerated client ID. Keep OAuth in memory
            # even if scdl writes its private config.
            write_config = config.write

            def write_without_oauth(file, *args, **kwargs):
                config["scdl"]["auth_token"] = ""
                try:
                    return write_config(file, *args, **kwargs)
                finally:
                    config["scdl"]["auth_token"] = token

            config.write = write_without_oauth
            return config

        scdl.scdl._get_config = private_config

    selection = Path(proof).with_name("selection")
    selected_ids = set(selection.read_text(encoding="ascii").splitlines()) if selection.is_file() else set()
    initialize = yt_dlp.YoutubeDL.__init__

    def signed_init(self, params=None, *args, **kwargs):
        opts = dict(params or {})
        if mode == "yt-dlp":
            opts.update(username="oauth", password=token)
        if selected_ids:
            match_filter = opts.get("match_filter")

            def check_selection(info, incomplete):
                track_id = info.get("id")
                if (track_id is not None or not incomplete) and track_id not in selected_ids:
                    # scdl can swallow DownloadError and exit successfully.
                    try:
                        with open(mismatch_path, "x", encoding="ascii"):
                            pass
                    except FileExistsError:
                        pass
                    except OSError:
                        try:
                            Path(proof).unlink(missing_ok=True)
                        finally:
                            os._exit(78)
                    raise DownloadError("SoundCloud track order changed after selection; rebuild the plan")

            # yt-dlp returns early on archive hits, before calling match_filter.
            # This also covers its preliminary archive lookup during extraction.
            in_archive = self.in_download_archive

            def selected_archive(info):
                archived = in_archive(info)
                if archived:
                    check_selection(info, False)
                return archived

            self.in_download_archive = selected_archive

            def selected_filter(info, *, incomplete=False):
                check_selection(info, incomplete)
                if match_filter:
                    return match_filter(info, incomplete=incomplete)

            opts["match_filter"] = selected_filter
        initialize(self, opts, *args, **kwargs)

    yt_dlp.YoutubeDL.__init__ = signed_init


fd = os.environ.pop("UDL_SOUNDCLOUD_AUTH_FD", None)
if fd is not None:
    try:
        launcher = os.environ.pop("UDL_SOUNDCLOUD_AUTH_LAUNCHER", "")
        if launcher:
            try:
                distribution = zipimport.zipimporter(launcher)
            except zipimport.ZipImportError:
                pass  # Installed Python entry points already have site-packages.
            else:
                if distribution.find_spec("__main__") and distribution.find_spec("yt_dlp"):
                    # Python adds a zipapp to sys.path only after sitecustomize.
                    sys.path.insert(0, launcher)
        with os.fdopen(int(fd), "r", encoding="ascii") as pipe:
            install(pipe.read(), os.environ.pop("UDL_SOUNDCLOUD_AUTH_MODE"),
                    os.environ.pop("UDL_SOUNDCLOUD_AUTH_PROOF"),
                    os.environ.pop("UDL_SOUNDCLOUD_SELECTION_MISMATCH"))
    except Exception:
        sys.stderr.write("SoundCloud could not initialize secure sign-in for this downloader\n")
        os._exit(78)
