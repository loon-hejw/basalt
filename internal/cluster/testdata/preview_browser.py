"""Used by TestPreviewChromium with a test-only TLS public key and local DNS."""
import sys
from urllib.parse import urlsplit
from playwright.sync_api import sync_playwright

control, sandbox, spki = sys.argv[1:]
with sync_playwright() as playwright:
    browser = playwright.chromium.launch(args=[
        "--no-proxy-server", "--host-resolver-rules=MAP *.test 127.0.0.1",
        "--ignore-certificate-errors-spki-list=" + spki,
    ])
    context = browser.new_context()
    page = context.new_page()
    entry = f"{control}/v1/sandboxes/{sandbox}/preview/8080/"
    page.goto(entry + "report?project=demo")
    assert page.url.startswith(control + "/_basalt/preview/login?")
    page.get_by_label("Controller bearer token").fill("red-alice")
    with page.expect_response(lambda res: res.request.method == "POST") as submitted:
        page.get_by_role("button", name="Open preview").click()
    assert submitted.value.status == 303, (submitted.value.status, page.locator("body").inner_text())
    page.get_by_text("asset loaded").wait_for(timeout=8000)
    final = urlsplit(page.url)
    assert final.hostname == f"8080-{sandbox}.apps.preview.test"
    assert (final.path, final.query) == ("/report", "project=demo")
    cookies = context.cookies()
    session = next(c for c in cookies if c["name"] == "__Host-Basalt-Preview-Session")
    assert session["httpOnly"] and session["secure"] and session["domain"] == final.hostname
    assert "__Host-" not in page.evaluate("document.cookie")
    assert all(c["domain"] == final.hostname for c in cookies)

    stranger = browser.new_context()
    other = stranger.new_page()
    other.goto(page.url)
    other.get_by_label("Controller bearer token").fill("red-bob")
    with other.expect_response(lambda res: res.request.method == "POST") as denied:
        other.get_by_role("button", name="Open preview").click()
    assert denied.value.status == 403
    stranger.close()

    # Use the public stop API on the controller origin, then reload the original preview.
    admin = context.new_page()
    admin.goto(control + "/healthz")
    status = admin.evaluate("""async path => (await fetch(path, {method:'POST',
        headers:{Authorization:'Bearer red-alice'}})).status""", f"/v1/sandboxes/{sandbox}/stop")
    assert status == 202, status
    assert page.reload().status == 409
    browser.close()
