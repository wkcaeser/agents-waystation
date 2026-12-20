#!/usr/bin/env node
// Harden the generated Android project: disable cleartext HTTP by default and
// permit it only for loopback server hosts (localhost / 127.0.0.1) plus Tauri's
// app-local asset origin (http://tauri.localhost, which serves the bundled
// Connect/settings pages) via a generated network security config.
// Non-loopback servers must use HTTPS; connect.html enforces that rule for
// user-entered servers and Android's cleartext policy backs it up.
//
// Tauri's template defines `manifestPlaceholders["usesCleartextTraffic"]` in
// build.gradle.kts (false for release) and the manifest only carries the
// placeholder. Patch the placeholder to false and also set the attributes
// explicitly on <application> so a template change cannot silently re-enable
// cleartext for every host.
import {
  cpSync,
  existsSync,
  mkdirSync,
  readdirSync,
  readFileSync,
  writeFileSync,
} from "node:fs";
import { dirname, join, resolve } from "node:path";

const androidRoot = process.argv[2] ?? "src/apps/shell-desktop/src-tauri/gen/android";
// Tauri's Android template ships its own default launcher icon; replace it with
// the Waystation "AW" set maintained in src-tauri/icons/android.
const waystationIcons = resolve(androidRoot, "..", "..", "icons/android");
if (existsSync(waystationIcons)) {
  cpSync(waystationIcons, join(androidRoot, "app/src/main/res"), { recursive: true });
  console.log(`android-patch-manifest: applied Waystation launcher icons from ${waystationIcons}`);
}

const gradle = join(androidRoot, "app/build.gradle.kts");
if (!existsSync(gradle)) {
  console.error(`android-patch-manifest: ${gradle} not found; run tauri android init first`);
  process.exit(1);
}
const before = readFileSync(gradle, "utf8");
const after = before.replace(
  /(manifestPlaceholders\["usesCleartextTraffic"\]\s*=\s*")(false|true)(")/g,
  "$1false$3",
);
if (after === before && !before.includes('manifestPlaceholders["usesCleartextTraffic"] = "false"')) {
  console.error("android-patch-manifest: cleartext placeholder not found in build.gradle.kts");
  process.exit(1);
}
writeFileSync(gradle, after);
console.log(`android-patch-manifest: disabled cleartext traffic in ${gradle}`);

// Android Network Security Config: deny cleartext globally, allow it only for
// loopback so `http://127.0.0.1:8080` and `http://localhost:8080` still work for
// local testing, and for Tauri's virtual app-asset origin `tauri.localhost`
// (bundled Connect/settings pages and the unauthenticated app return URL). The
// latter is served by the app itself, not a network destination; a LAN server
// must be reached over HTTPS.
const networkConfig = `<?xml version="1.0" encoding="utf-8"?>
<network-security-config>
    <base-config cleartextTrafficPermitted="false" />
    <domain-config cleartextTrafficPermitted="true">
        <domain includeSubdomains="false">localhost</domain>
        <domain includeSubdomains="false">127.0.0.1</domain>
        <domain includeSubdomains="false">tauri.localhost</domain>
    </domain-config>
</network-security-config>
`;
const resXmlDir = join(androidRoot, "app/src/main/res/xml");
mkdirSync(resXmlDir, { recursive: true });
const networkConfigPath = join(resXmlDir, "network_security_config.xml");
if (!existsSync(networkConfigPath) || readFileSync(networkConfigPath, "utf8") !== networkConfig) {
  writeFileSync(networkConfigPath, networkConfig);
  console.log(`android-patch-manifest: wrote local-only cleartext policy (loopback + tauri.localhost) to ${networkConfigPath}`);
}

function setAttributeOnApplication(xml, name, value) {
  const application = /<application\b[^>]*>/.exec(xml);
  if (!application) return { xml, found: false };
  const tag = application[0];
  const attribute = new RegExp(`\\s${name}="[^"]*"`);
  let next = tag;
  if (attribute.test(next)) {
    next = next.replace(attribute, ` ${name}="${value}"`);
  } else {
    const selfClosing = next.endsWith("/>");
    const base = selfClosing ? next.slice(0, -2) : next.slice(0, -1);
    next = `${base} ${name}="${value}"${selfClosing ? "/>" : ">"}`;
  }
  if (next === tag) return { xml, found: true };
  return {
    xml: xml.slice(0, application.index) + next + xml.slice(application.index + tag.length),
    found: true,
  };
}

// The manifest attributes back up the Gradle placeholder and the generated
// network security config. Keep both literal so a future Tauri template update
// cannot reintroduce app-wide cleartext.
const cleartextManifestPath = join(androidRoot, "app/src/main/AndroidManifest.xml");
if (existsSync(cleartextManifestPath)) {
  let manifestXml = readFileSync(cleartextManifestPath, "utf8");
  let patched = setAttributeOnApplication(manifestXml, "android:usesCleartextTraffic", "false");
  if (!patched.found) {
    console.warn("android-patch-manifest: <application> not found; cleartext attributes not applied");
  } else {
    manifestXml = patched.xml;
    patched = setAttributeOnApplication(
      manifestXml,
      "android:networkSecurityConfig",
      "@xml/network_security_config",
    );
    manifestXml = patched.xml;
    if (patched.found) {
      writeFileSync(cleartextManifestPath, manifestXml);
      console.log(
        `android-patch-manifest: applied networkSecurityConfig and usesCleartextTraffic=false in ${cleartextManifestPath}`,
      );
    }
  }
} else {
  console.warn("android-patch-manifest: AndroidManifest.xml not found; cleartext attributes not applied");
}

// The Tauri Android template enables edge-to-edge in MainActivity but does not
// inset the WebView, which leaves the app under the status bar. Apply the system
// bar + display-cutout insets as padding on the content view so the web client
// (including its fixed headers and menus) stays inside the usable area.
const activity = findMainActivity(androidRoot);
if (activity !== null) {
  let source = readFileSync(activity, "utf8");
  if (!source.includes("setOnApplyWindowInsetsListener")) {
    const imports = [
      "import android.app.AlertDialog",
      "import android.app.DownloadManager",
      "import android.content.ContentValues",
      "import android.content.Intent",
      "import android.net.Uri",
      "import android.os.Build",
      "import android.os.Environment",
      "import android.provider.MediaStore",
      "import android.util.Base64",
      "import android.view.View",
      "import android.view.ViewGroup",
      "import android.webkit.CookieManager",
      "import android.webkit.JavascriptInterface",
      "import android.webkit.URLUtil",
      "import android.webkit.WebView",
      "import android.widget.Toast",
      "import androidx.core.view.ViewCompat",
      "import androidx.core.view.WindowInsetsCompat",
      "import java.io.File",
      "import java.net.HttpURLConnection",
      "import java.net.URL",
    ].join("\n");
    source = source.replace(/^(package [^\n]+\n)/, `$1\n${imports}\n`);
    source = source.replace(
      `    enableEdgeToEdge()
    super.onCreate(savedInstanceState)`,
      `    enableEdgeToEdge()
    super.onCreate(savedInstanceState)
    val content = findViewById<View>(android.R.id.content)
    ViewCompat.setOnApplyWindowInsetsListener(content) { view, insets ->
      val bars = insets.getInsets(
        WindowInsetsCompat.Type.systemBars() or WindowInsetsCompat.Type.displayCutout() or WindowInsetsCompat.Type.ime()
      )
      view.setPadding(bars.left, bars.top, bars.right, bars.bottom)
      insets
    }
    ViewCompat.requestApplyInsets(content)
    content.post { setupDownloadBridge(content) }`,
    );
    source = source.replace(
      `class MainActivity : TauriActivity() {`,
      `class MainActivity : TauriActivity() {\n  private var downloadBridgeAttempts = 0\n  private var pendingDownloadUrl: String? = null\n  private var pendingDownloadName: String? = null\n  private var pendingBlobBytes: ByteArray? = null\n  private var pendingBlobMime: String? = null\n  private var downloadCancelled = false\n\n  companion object {\n    private const val REQUEST_SAVE_DOWNLOAD = 7103\n  }\n\n  // The workspace WebView is created by the shell after the Activity's own\n  // Connect-page WebView, so a one-shot lookup misses the page that downloads.\n  private fun setupDownloadBridge(root: View) {\n    attachDownloadBridge(root)\n    if (downloadBridgeAttempts < 60) {\n      downloadBridgeAttempts += 1\n      root.postDelayed({ setupDownloadBridge(root) }, 500L)\n    }\n  }\n\n  private fun attachDownloadBridge(view: View) {\n    if (view is WebView) {\n      if (view.tag == "aw-download-bridge") return\n      view.tag = "aw-download-bridge"\n      view.addJavascriptInterface(DownloadBridge(), "AWAndroidDownload")\n      view.setDownloadListener { url, _, contentDisposition, mimeType, _ ->\n        val name = URLUtil.guessFileName(url, contentDisposition, mimeType)\n        runOnUiThread { startDownloadWithPicker(url, name) }\n      }\n      return\n    }\n    if (view is ViewGroup) {\n      for (index in 0 until view.childCount) attachDownloadBridge(view.getChildAt(index))\n    }\n  }\n\n  private fun sanitizeDownloadName(name: String): String {\n    val trimmed = name.trim().substringAfterLast('/').ifEmpty { "download" }\n    return if (trimmed.startsWith(".")) "_" + trimmed else trimmed\n  }\n\n  private fun guessMimeType(name: String): String {\n    return when (name.substringAfterLast('.', "").lowercase()) {\n      "apk" -> "application/vnd.android.package-archive"\n      "pdf" -> "application/pdf"\n      "zip" -> "application/zip"\n      "png" -> "image/png"\n      "jpg", "jpeg" -> "image/jpeg"\n      "gif" -> "image/gif"\n      "webp" -> "image/webp"\n      "mp4" -> "video/mp4"\n      "txt", "md", "log" -> "text/plain"\n      "json" -> "application/json"\n      else -> "application/octet-stream"\n    }\n  }\n\n  // Ask the system "save as" picker where to store the file, so the user can\n  // choose any folder/storage provider instead of the fixed Download folder.\n  private fun startDownloadWithPicker(url: String, rawName: String) {\n    val parsed = try { Uri.parse(url) } catch (_: Exception) { null }\n    if (parsed == null || (parsed.scheme != "http" && parsed.scheme != "https")) {\n      Toast.makeText(this, "无法下载：链接无效", Toast.LENGTH_LONG).show()\n      return\n    }\n    val name = sanitizeDownloadName(rawName)\n    pendingDownloadUrl = url\n    pendingDownloadName = name\n    pendingBlobBytes = null\n    pendingBlobMime = null\n    launchSavePicker(name, guessMimeType(name), url)\n  }\n\n  private fun saveBlobWithPicker(bytes: ByteArray, rawName: String, mime: String) {\n    val name = sanitizeDownloadName(rawName)\n    pendingBlobBytes = bytes\n    pendingBlobMime = if (mime.isBlank()) "application/octet-stream" else mime\n    pendingDownloadUrl = null\n    pendingDownloadName = name\n    launchSavePicker(name, pendingBlobMime ?: "application/octet-stream", null)\n  }\n\n  private fun launchSavePicker(name: String, mime: String, fallbackUrl: String?) {\n    val intent = Intent(Intent.ACTION_CREATE_DOCUMENT).apply {\n      addCategory(Intent.CATEGORY_OPENABLE)\n      type = mime\n      putExtra(Intent.EXTRA_TITLE, name)\n    }\n    try {\n      startActivityForResult(intent, REQUEST_SAVE_DOWNLOAD)\n    } catch (error: Exception) {\n      pendingDownloadUrl = null\n      pendingDownloadName = null\n      pendingBlobBytes = null\n      pendingBlobMime = null\n      if (fallbackUrl != null) {\n        enqueueSystemDownload(fallbackUrl, name)\n      } else {\n        Toast.makeText(this, "无法选择保存位置", Toast.LENGTH_LONG).show()\n      }\n    }\n  }\n\n  // Last-resort path when no document provider is available.\n  private fun enqueueSystemDownload(url: String, name: String) {\n    try {\n      val request = DownloadManager.Request(Uri.parse(url))\n      CookieManager.getInstance().getCookie(url)?.let { request.addRequestHeader("Cookie", it) }\n      request.setNotificationVisibility(DownloadManager.Request.VISIBILITY_VISIBLE_NOTIFY_COMPLETED)\n      request.setDestinationInExternalPublicDir(Environment.DIRECTORY_DOWNLOADS, name)\n      (getSystemService(DOWNLOAD_SERVICE) as DownloadManager).enqueue(request)\n      Toast.makeText(this, "已交给系统下载：Download 目录", Toast.LENGTH_LONG).show()\n    } catch (error: Exception) {\n      Toast.makeText(this, "下载失败：" + (error.message ?: ""), Toast.LENGTH_LONG).show()\n    }\n  }\n\n  override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {\n    super.onActivityResult(requestCode, resultCode, data)\n    if (requestCode != REQUEST_SAVE_DOWNLOAD) return\n    val target = data?.data\n    val name = pendingDownloadName ?: "download"\n    val bytes = pendingBlobBytes\n    val url = pendingDownloadUrl\n    val mime = pendingBlobMime ?: guessMimeType(name)\n    pendingBlobBytes = null\n    pendingBlobMime = null\n    pendingDownloadUrl = null\n    pendingDownloadName = null\n    if (resultCode != RESULT_OK || target == null) {\n      Toast.makeText(this, "已取消下载", Toast.LENGTH_SHORT).show()\n      return\n    }\n    if (bytes != null) {\n      try {\n        contentResolver.openOutputStream(target)?.use { it.write(bytes) }\n        showDownloadResult(target, name, mime)\n      } catch (error: Exception) {\n        Toast.makeText(this, "保存失败：" + (error.message ?: ""), Toast.LENGTH_LONG).show()\n      }\n      return\n    }\n    if (url != null) downloadToUri(url, name, mime, target)\n  }\n\n  private fun downloadToUri(url: String, name: String, mime: String, target: Uri) {\n    downloadCancelled = false\n    val dialog = AlertDialog.Builder(this)\n      .setTitle("正在下载")\n      .setMessage(name)\n      .setCancelable(false)\n      .setNegativeButton("取消") { _, _ -> downloadCancelled = true }\n      .create()\n    dialog.show()\n    Thread {\n      var connection: HttpURLConnection? = null\n      try {\n        val http = URL(url).openConnection() as HttpURLConnection\n        connection = http\n        http.connectTimeout = 15000\n        http.readTimeout = 30000\n        http.instanceFollowRedirects = true\n        CookieManager.getInstance().getCookie(url)?.let { http.setRequestProperty("Cookie", it) }\n        http.setRequestProperty("Accept", "*/*")\n        val code = http.responseCode\n        if (code < 200 || code >= 300) throw IllegalStateException("HTTP " + code)\n        contentResolver.openOutputStream(target)?.use { out ->\n          http.inputStream.use { input ->\n            val buffer = ByteArray(64 * 1024)\n            while (true) {\n              if (downloadCancelled) throw InterruptedException()\n              val read = input.read(buffer)\n              if (read < 0) break\n              out.write(buffer, 0, read)\n            }\n            out.flush()\n          }\n        }\n        runOnUiThread {\n          if (!isFinishing) {\n            dialog.dismiss()\n            showDownloadResult(target, name, mime)\n          }\n        }\n      } catch (error: Exception) {\n        runOnUiThread {\n          if (!isFinishing) {\n            dialog.dismiss()\n            if (error is InterruptedException) {\n              Toast.makeText(this, "已取消下载", Toast.LENGTH_SHORT).show()\n            } else {\n              Toast.makeText(this, "下载失败：" + (error.message ?: ""), Toast.LENGTH_LONG).show()\n            }\n          }\n        }\n      } finally {\n        connection?.disconnect()\n      }\n    }.start()\n  }\n\n  private fun showDownloadResult(target: Uri, name: String, mime: String) {\n    try {\n      AlertDialog.Builder(this)\n        .setTitle("下载完成")\n        .setMessage("已保存：" + name)\n        .setPositiveButton("打开") { _, _ -> openDownloadedFile(target, mime) }\n        .setNegativeButton("完成", null)\n        .show()\n    } catch (_: Exception) {\n    }\n  }\n\n  private fun openDownloadedFile(target: Uri, mime: String) {\n    try {\n      val intent = Intent(Intent.ACTION_VIEW).apply {\n        setDataAndType(target, mime)\n        addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)\n        addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)\n      }\n      startActivity(intent)\n    } catch (error: Exception) {\n      Toast.makeText(this, "无法打开文件：" + (error.message ?: ""), Toast.LENGTH_LONG).show()\n    }\n  }\n\n  inner class DownloadBridge {\n    @JavascriptInterface\n    fun downloadUrl(url: String, name: String) {\n      runOnUiThread { startDownloadWithPicker(url, name) }\n    }\n\n    @JavascriptInterface\n    fun saveBase64(base64: String, name: String, mime: String) {\n      val bytes = try { Base64.decode(base64, Base64.DEFAULT) } catch (_: Exception) { return }\n      runOnUiThread { saveBlobWithPicker(bytes, name, mime) }\n    }\n  }`,
    );
    writeFileSync(activity, source);
    console.log(`android-patch-manifest: applied safe-area/download bridge in ${activity}`);
  }
} else {
  console.warn("android-patch-manifest: MainActivity.kt not found; Android patches not applied");
}

// Keep the WebView resizable when the soft keyboard opens. Combined with the
// IME insets above, the composer stays above the keyboard instead of being
// covered by it.
// OAuth deep link: the system browser finishes Google sign-in and redirects
// to waystation://oauth/callback. The activity receives that intent (cold
// start via onCreate, running app via singleTask/onNewIntent) and forwards the
// URL to the Connect page, whose PKCE verifier redeems the one-time code.
if (activity !== null) {
  let source = readFileSync(activity, "utf8");
  if (!source.includes("AW_OAUTH_DEEP_LINK")) {
    if (!source.includes("import android.content.Intent") || !source.includes("import org.json.JSONObject")) {
      const extraImports = [];
      if (!source.includes("import android.content.Intent")) extraImports.push("import android.content.Intent");
      if (!source.includes("import org.json.JSONObject")) extraImports.push("import org.json.JSONObject");
      source = source.replace(/^(package [^\n]+\n)/, "$1\n" + extraImports.join("\n") + "\n");
    }
    const oauthImports = [];
    if (!source.includes("private fun findWebView")) {
      oauthImports.push(
        "  private fun findWebView(view: View): WebView? {\n" +
        "    if (view is WebView) return view\n" +
        "    if (view is ViewGroup) {\n" +
        "      for (index in 0 until view.childCount) {\n" +
        "        findWebView(view.getChildAt(index))?.let { return it }\n" +
        "      }\n" +
        "    }\n" +
        "    return null\n" +
        "  }"
      );
    }
    const methods = [
      "  // AW_OAUTH_DEEP_LINK",
      "  private var pendingOAuthCallback: String? = null",
      "  private var oauthCallbackAttempts = 0",
      "",
      "  private fun isOAuthCallbackUri(raw: String): Boolean {",
      "    val uri = try { Uri.parse(raw) } catch (_: Exception) { return false }",
      "    return uri.scheme == \"waystation\" && uri.host == \"oauth\" && uri.path == \"/callback\"",
      "  }",
      "",
      "  private fun captureOAuthCallback(raw: String?) {",
      "    if (raw.isNullOrEmpty() || !isOAuthCallbackUri(raw)) return",
      "    pendingOAuthCallback = raw",
      "    oauthCallbackAttempts = 0",
      "    deliverOAuthCallback()",
      "  }",
      "",
      "  private fun scheduleOAuthDelivery() {",
      "    if (oauthCallbackAttempts >= 80) { pendingOAuthCallback = null; return }",
      "    oauthCallbackAttempts += 1",
      "    val anchor: View = findViewById<View>(android.R.id.content) ?: window.decorView",
      "    anchor.postDelayed({ deliverOAuthCallback() }, 250L)",
      "  }",
      "",
      "  private fun findConnectWebView(view: View): WebView? {",
      "    if (view is WebView) {",
      "      val url = view.url ?: \"\"",
      "      if (url.contains(\"/connect.html\")) return view",
      "    }",
      "    if (view is ViewGroup) {",
      "      for (index in 0 until view.childCount) {",
      "        findConnectWebView(view.getChildAt(index))?.let { return it }",
      "      }",
      "    }",
      "    return null",
      "  }",
      "",
      "  private fun deliverOAuthCallback() {",
      "    val raw = pendingOAuthCallback ?: return",
      "    val content = findViewById<View>(android.R.id.content)",
      "    if (content == null) { scheduleOAuthDelivery(); return }",
      "    val connect = findConnectWebView(content)",
      "    if (connect == null) { scheduleOAuthDelivery(); return }",
      "    val quoted = JSONObject.quote(raw)",
      "    val script = \"(function(){try{if(typeof window.__AW_OAUTH_CALLBACK__==='function'){window.__AW_OAUTH_CALLBACK__(\" + quoted + \");return 'ok';}}catch(e){}return 'missing';})()\"",
      "    connect.evaluateJavascript(script) { result ->",
      "      if (result?.contains(\"ok\") != true) {",
      "        connect.evaluateJavascript(\"try{localStorage.setItem('waystation.oauthCallback', \" + quoted + \")}catch(e){}\", null)",
      "        connect.post { connect.reload() }",
      "      }",
      "      pendingOAuthCallback = null",
      "    }",
      "  }",
      "",
      "  override fun onNewIntent(intent: Intent) {",
      "    super.onNewIntent(intent)",
      "    setIntent(intent)",
      "    intent.data?.let { captureOAuthCallback(it.toString()) }",
      "  }",
    ].join("\n");
    const injection = oauthImports.length > 0 ? oauthImports.join("\n") + "\n\n" + methods : methods;
    const onCreateAnchor = "  override fun onCreate(savedInstanceState: Bundle?) {";
    if (!source.includes(onCreateAnchor)) {
      console.warn("android-patch-manifest: MainActivity.onCreate not found; OAuth deep link not wired");
    } else {
      source = source.replace(onCreateAnchor, injection + "\n\n" + onCreateAnchor);
      const superCall = "    super.onCreate(savedInstanceState)\n";
      if (!source.includes(superCall)) {
        console.warn("android-patch-manifest: super.onCreate not found; OAuth deep link cold start not wired");
      } else {
        source = source.replace(
          superCall,
          superCall + "    intent?.data?.let { captureOAuthCallback(it.toString()) }\n",
        );
      }
      writeFileSync(activity, source);
      console.log(`android-patch-manifest: wired OAuth deep link in ${activity}`);
    }
  }

  // The custom scheme has to be declared on the launcher activity; the browser
  // resolves the server's redirect to this intent-filter.
  let manifestXml = readFileSync(join(androidRoot, "app/src/main/AndroidManifest.xml"), "utf8");
  if (!manifestXml.includes('android:scheme="waystation"')) {
    const activityIndex = manifestXml.indexOf('android:name=".MainActivity"');
    const activityClose = activityIndex >= 0 ? manifestXml.indexOf("</activity>", activityIndex) : -1;
    if (activityClose >= 0) {
      const intentFilter = [
        '            <intent-filter>',
        '                <action android:name="android.intent.action.VIEW" />',
        '',
        '                <category android:name="android.intent.category.DEFAULT" />',
        '                <category android:name="android.intent.category.BROWSABLE" />',
        '',
        '                <data android:host="oauth" android:path="/callback" android:scheme="waystation" />',
        '            </intent-filter>',
        '',
      ].join("\n");
      const closeLineStart = manifestXml.lastIndexOf("\n", activityClose) + 1;
      manifestXml = manifestXml.slice(0, closeLineStart) + intentFilter + manifestXml.slice(closeLineStart);
      writeFileSync(join(androidRoot, "app/src/main/AndroidManifest.xml"), manifestXml);
      console.log("android-patch-manifest: registered waystation://oauth/callback");
    } else {
      console.warn("android-patch-manifest: MainActivity launch mode not found; deep link not registered");
    }
  }
}

const manifest = join(androidRoot, "app/src/main/AndroidManifest.xml");
if (existsSync(manifest)) {
  let xml = readFileSync(manifest, "utf8");
  if (!xml.includes('android:windowSoftInputMode="adjustResize"')) {
    xml = xml.replace(/(<activity\b[^>]*android:name="\.MainActivity"[^>]*?)(\/?>)/, '$1 android:windowSoftInputMode="adjustResize"$2');
    writeFileSync(manifest, xml);
    console.log(`android-patch-manifest: enabled adjustResize in ${manifest}`);
  }
}

function findMainActivity(root) {
  const direct = join(root, "app/src/main/java/com/wkcaeser/waystation/MainActivity.kt");
  if (existsSync(direct)) return direct;
  const stack = [join(root, "app/src/main/java")];
  while (stack.length > 0) {
    const current = stack.pop();
    if (!existsSync(current)) continue;
    for (const entry of readdirSync(current, { withFileTypes: true })) {
      const next = join(current, entry.name);
      if (entry.isDirectory()) stack.push(next);
      else if (entry.isFile() && entry.name === "MainActivity.kt") return next;
    }
  }
  return null;
}
