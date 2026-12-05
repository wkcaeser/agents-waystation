#!/usr/bin/env node
// Allow self-hosted servers reachable over plain HTTP (LAN / 127.0.0.1) in the
// generated Android project. Tauri's template defines
// `manifestPlaceholders["usesCleartextTraffic"]` in build.gradle.kts (false for
// release); the manifest only carries the placeholder, so patch the Gradle
// placeholder instead of hard-coding an attribute.
import { cpSync, existsSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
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
const after = before.replace(/(manifestPlaceholders\["usesCleartextTraffic"\]\s*=\s*")(false|true)(")/g, '$1true$3');
if (after === before && !before.includes('manifestPlaceholders["usesCleartextTraffic"] = "true"')) {
  console.error("android-patch-manifest: cleartext placeholder not found in build.gradle.kts");
  process.exit(1);
}
writeFileSync(gradle, after);
console.log(`android-patch-manifest: enabled cleartext traffic in ${gradle}`);

// The Tauri Android template enables edge-to-edge in MainActivity but does not
// inset the WebView, which leaves the app under the status bar. Apply the system
// bar + display-cutout insets as padding on the content view so the web client
// (including its fixed headers and menus) stays inside the usable area.
const activity = findMainActivity(androidRoot);
if (activity !== null) {
  let source = readFileSync(activity, "utf8");
  if (!source.includes("setOnApplyWindowInsetsListener")) {
    const imports = [
      "import android.app.DownloadManager",
      "import android.content.ContentValues",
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
      `class MainActivity : TauriActivity() {\n  private fun setupDownloadBridge(root: View) {\n    val webView = findWebView(root) ?: return\n    if (webView.tag == "aw-download-bridge") return\n    webView.tag = "aw-download-bridge"\n    webView.addJavascriptInterface(DownloadBridge(), "AWAndroidDownload")\n    webView.setDownloadListener { url, _, contentDisposition, mimeType, _ ->\n      try {\n        val name = URLUtil.guessFileName(url, contentDisposition, mimeType)\n        val request = DownloadManager.Request(Uri.parse(url))\n        CookieManager.getInstance().getCookie(url)?.let { request.addRequestHeader("Cookie", it) }\n        request.setMimeType(mimeType)\n        request.setNotificationVisibility(DownloadManager.Request.VISIBILITY_VISIBLE_NOTIFY_COMPLETED)\n        request.setDestinationInExternalPublicDir(Environment.DIRECTORY_DOWNLOADS, name)\n        (getSystemService(DOWNLOAD_SERVICE) as DownloadManager).enqueue(request)\n        Toast.makeText(this, "下载已开始", Toast.LENGTH_SHORT).show()\n      } catch (error: Exception) {\n        Toast.makeText(this, "下载失败: ${'$'}{error.message}", Toast.LENGTH_LONG).show()\n      }\n    }\n  }\n\n  private fun findWebView(view: View): WebView? {\n    if (view is WebView) return view\n    if (view is ViewGroup) {\n      for (index in 0 until view.childCount) {\n        findWebView(view.getChildAt(index))?.let { return it }\n      }\n    }\n    return null\n  }\n\n  inner class DownloadBridge {\n    @JavascriptInterface\n    fun downloadUrl(url: String, name: String) {\n      runOnUiThread {\n        try {\n          val safeName = URLUtil.guessFileName(url, null, null).ifEmpty { name }\n          val request = DownloadManager.Request(Uri.parse(url))\n          CookieManager.getInstance().getCookie(url)?.let { request.addRequestHeader("Cookie", it) }\n          request.setNotificationVisibility(DownloadManager.Request.VISIBILITY_VISIBLE_NOTIFY_COMPLETED)\n          request.setDestinationInExternalPublicDir(Environment.DIRECTORY_DOWNLOADS, safeName)\n          (getSystemService(DOWNLOAD_SERVICE) as DownloadManager).enqueue(request)\n          Toast.makeText(this@MainActivity, "下载已开始", Toast.LENGTH_SHORT).show()\n        } catch (error: Exception) {\n          Toast.makeText(this@MainActivity, "下载失败: ${'$'}{error.message}", Toast.LENGTH_LONG).show()\n        }\n      }\n    }\n\n    @JavascriptInterface\n    fun saveBase64(base64: String, name: String, mime: String) {\n      val bytes = try { Base64.decode(base64, Base64.DEFAULT) } catch (_: Exception) { return }\n      runOnUiThread {\n        try {\n          val safeName = name.replace(Regex("[^A-Za-z0-9._-]"), "_")\n          if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {\n            val values = ContentValues().apply {\n              put(MediaStore.Downloads.DISPLAY_NAME, safeName)\n              put(MediaStore.Downloads.MIME_TYPE, mime.ifEmpty { "application/octet-stream" })\n              put(MediaStore.Downloads.RELATIVE_PATH, Environment.DIRECTORY_DOWNLOADS)\n              put(MediaStore.Downloads.IS_PENDING, 1)\n            }\n            val resolver = contentResolver\n            val uri = resolver.insert(MediaStore.Downloads.EXTERNAL_CONTENT_URI, values)\n            if (uri != null) {\n              resolver.openOutputStream(uri)?.use { it.write(bytes) }\n              values.clear(); values.put(MediaStore.Downloads.IS_PENDING, 0)\n              resolver.update(uri, values, null, null)\n              Toast.makeText(this@MainActivity, "已保存到下载目录", Toast.LENGTH_SHORT).show()\n            }\n          } else {\n            val dir = Environment.getExternalStoragePublicDirectory(Environment.DIRECTORY_DOWNLOADS)\n            dir.mkdirs()\n            File(dir, safeName).writeBytes(bytes)\n            Toast.makeText(this@MainActivity, "已保存到下载目录", Toast.LENGTH_SHORT).show()\n          }\n        } catch (error: Exception) {\n          Toast.makeText(this@MainActivity, "保存失败: ${'$'}{error.message}", Toast.LENGTH_LONG).show()\n        }\n      }\n    }\n  }`,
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
