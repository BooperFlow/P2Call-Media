package app.p2call.media

import android.Manifest
import android.annotation.SuppressLint
import android.app.Activity
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.os.PowerManager
import android.provider.Settings
import android.view.Gravity
import android.view.ViewGroup.LayoutParams.MATCH_PARENT
import android.view.ViewGroup.LayoutParams.WRAP_CONTENT
import android.view.WindowInsets
import android.webkit.JavascriptInterface
import android.webkit.WebChromeClient
import android.webkit.WebResourceRequest
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.Button
import android.widget.FrameLayout
import android.widget.LinearLayout
import android.widget.TextView
import java.io.File
import java.net.HttpURLConnection
import java.net.URL
import java.net.URLEncoder
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import kotlin.concurrent.thread
import org.json.JSONObject

/** Окно с той же панелью, что и на компьютере: её показывает сам сервер. */
class MainActivity : Activity() {
    private lateinit var root: FrameLayout
    private lateinit var web: WebView
    private lateinit var words: TextView
    private lateinit var again: Button
    private lateinit var waiting: LinearLayout
    private val main = Handler(Looper.getMainLooper())
    private var shown = ""
    private var visible = false

    /** Копия, которую выбрали: если она закрыта, страница спросит пароль и попросит открыть снова. */
    @Volatile
    private var picked: Uri? = null

    override fun onCreate(state: Bundle?) {
        super.onCreate(state)
        root = FrameLayout(this)
        root.setBackgroundColor(getColor(R.color.ground))
        root.setOnApplyWindowInsetsListener { view, insets ->
            if (Build.VERSION.SDK_INT >= 30) {
                val bars = insets.getInsets(WindowInsets.Type.systemBars() or WindowInsets.Type.displayCutout() or WindowInsets.Type.ime())
                view.setPadding(bars.left, bars.top, bars.right, bars.bottom)
                WindowInsets.CONSUMED
            } else {
                view.onApplyWindowInsets(insets)
            }
        }
        root.fitsSystemWindows = Build.VERSION.SDK_INT < 30
        words = TextView(this).apply { textSize = 18f; gravity = Gravity.CENTER }
        again = Button(this).apply {
            setText(R.string.start)
            setOnClickListener { turnOn() }
        }
        waiting = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            gravity = Gravity.CENTER
            addView(words, LinearLayout.LayoutParams(WRAP_CONTENT, WRAP_CONTENT))
            addView(again, LinearLayout.LayoutParams(WRAP_CONTENT, WRAP_CONTENT).apply { topMargin = 48 })
        }
        web = page()
        root.addView(waiting, MATCH_PARENT, MATCH_PARENT)
        root.addView(web, MATCH_PARENT, MATCH_PARENT)
        setContentView(root)
        web.visibility = WebView.GONE
        if (Build.VERSION.SDK_INT >= 33) requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), 1)
        if (ServerService.isWanted(this)) turnOn() else turnedOff()
    }

    override fun onResume() {
        super.onResume()
        visible = true
        web.onResume()
        look()
    }

    override fun onPause() {
        visible = false
        web.onPause()
        super.onPause()
    }

    @SuppressLint("SetJavaScriptEnabled")
    private fun page() = WebView(this).apply {
        settings.javaScriptEnabled = true
        settings.domStorageEnabled = true
        settings.allowFileAccess = false
        settings.allowContentAccess = false
        // Стандартные окна подтверждения.
        webChromeClient = WebChromeClient()
        webViewClient = object : WebViewClient() {
            // Чужих страниц здесь не бывает.
            override fun shouldOverrideUrlLoading(view: WebView, request: WebResourceRequest) =
                !request.url.toString().startsWith(shown.substringBefore('#').ifEmpty { "-" })
        }
        addJavascriptInterface(Phone(), "Phone")
    }

    private fun turnOn() {
        words.setText(R.string.starting)
        again.visibility = Button.GONE
        ServerService.wanted(this, true)
        ServerService.start(this)
        look()
    }

    private fun turnedOff() {
        shown = ""
        web.visibility = WebView.GONE
        web.loadUrl("about:blank")
        words.setText(R.string.stopped)
        again.visibility = Button.VISIBLE
    }

    /** Ждёт, пока сервер ответит, и показывает его панель. Сменился адрес — открывает заново. */
    private fun look() {
        main.removeCallbacksAndMessages(null)
        if (!visible) return
        if (!ServerService.isWanted(this)) {
            if (shown.isNotEmpty() || again.visibility != Button.VISIBLE) turnedOff()
            main.postDelayed(::look, 1000)
            return
        }
        thread {
            val address = runCatching { door() }.getOrNull()
            main.post {
                if (address != null && address != shown && !isDestroyed && ServerService.isWanted(this)) {
                    shown = address
                    web.loadUrl(address)
                    web.visibility = WebView.VISIBLE
                }
                main.postDelayed(::look, if (shown.isEmpty()) 300 else 3000)
            }
        }
    }

    private fun door(): String {
        val door = JSONObject(File(ServerService.dir(this), "panel.json").readText())
        val place = "http://${door.getString("address")}/"
        val ask = URL(place + "texts.json").openConnection() as HttpURLConnection
        ask.connectTimeout = 1000
        ask.readTimeout = 1000
        try {
            check(ask.responseCode == 200)
        } finally {
            ask.disconnect()
        }
        return place + "#" + door.getString("token")
    }

    /** Копия базы: место для неё или готовый файл человек выбирает в окне Android. */
    @Deprecated("Deprecated in Java")
    override fun onActivityResult(request: Int, result: Int, data: Intent?) {
        super.onActivityResult(request, result, data)
        val file = data?.data ?: return
        if (result != RESULT_OK) return
        when (request) {
            SAVE -> work("copyDone(true, ") { saveBase(file) }
            OPEN -> {
                picked = file
                work("copyDone(false, ") { openBase(file, "") }
            }
            FOLDER -> runCatching { Copies.choose(this, file) }.onSuccess { web.evaluateJavascript("folderDone(${JSONObject.quote(it)})", null) }
        }
    }

    /** Делает долгое в стороне и говорит странице, чем кончилось. */
    private fun work(answer: String, job: () -> String) {
        thread {
            val fault = runCatching(job).getOrDefault("failed")
            main.post { if (!isDestroyed) web.evaluateJavascript("$answer'${fault.filter { it in 'a'..'z' || it == '_' }}')", null) }
        }
    }

    private fun saveBase(file: Uri): String {
        val ask = panel(this, "base/copy")
        try {
            if (ask.responseCode != 200) return "failed"
            // «wt»: если выбрали прежний файл, от него не должно остаться хвоста.
            contentResolver.openOutputStream(file, "wt")!!.use { ask.inputStream.copyTo(it) }
        } finally {
            ask.disconnect()
        }
        return ""
    }

    private fun openBase(file: Uri, password: String): String {
        val ask = panel(this, "base/restore")
        try {
            ask.requestMethod = "POST"
            ask.doOutput = true
            ask.setRequestProperty("P2Call-Password", URLEncoder.encode(password, "UTF-8"))
            ask.setChunkedStreamingMode(0)
            contentResolver.openInputStream(file)!!.use { from -> ask.outputStream.use { from.copyTo(it) } }
            if (ask.responseCode == 200) return ""
            return JSONObject(ask.errorStream.bufferedReader().readText()).optString("fault", "failed")
        } finally {
            ask.disconnect()
        }
    }

    private companion object {
        const val SAVE = 2
        const val OPEN = 3
        const val FOLDER = 4
    }

    /** Чего страница сама не может. */
    private inner class Phone {
        @JavascriptInterface
        fun share(text: String) {
            val send = Intent(Intent.ACTION_SEND).setType("text/plain").putExtra(Intent.EXTRA_TEXT, text)
            startActivity(Intent.createChooser(send, null))
        }

        @JavascriptInterface
        fun saveBase() {
            val name = "p2call-base-${SimpleDateFormat("yyyy-MM-dd", Locale.US).format(Date())}.db"
            val pick = Intent(Intent.ACTION_CREATE_DOCUMENT).addCategory(Intent.CATEGORY_OPENABLE)
            startActivityForResult(pick.setType("application/octet-stream").putExtra(Intent.EXTRA_TITLE, name), SAVE)
        }

        @JavascriptInterface
        fun openBase() {
            startActivityForResult(Intent(Intent.ACTION_OPEN_DOCUMENT).addCategory(Intent.CATEGORY_OPENABLE).setType("*/*"), OPEN)
        }

        @JavascriptInterface
        fun openAgain(password: String) {
            val file = picked ?: return
            work("copyDone(false, ") { openBase(file, password) }
        }

        @JavascriptInterface
        fun chooseFolder() {
            startActivityForResult(Intent(Intent.ACTION_OPEN_DOCUMENT_TREE), FOLDER)
        }

        @JavascriptInterface
        fun copyNow() = work("autoDone(") { Copies.make(this@MainActivity, now = true) }

        /** Разрешена ли работа в фоне без ограничений. */
        @JavascriptInterface
        fun free(): Boolean = getSystemService(PowerManager::class.java).isIgnoringBatteryOptimizations(packageName)

        @SuppressLint("BatteryLife")
        @JavascriptInterface
        fun setFree() {
            startActivity(Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS, Uri.parse("package:$packageName")))
        }

        @JavascriptInterface
        fun stop() {
            ServerService.stop(this@MainActivity)
        }
    }
}
