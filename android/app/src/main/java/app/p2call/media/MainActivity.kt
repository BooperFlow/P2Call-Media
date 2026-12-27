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

    /** Чего страница сама не может. */
    private inner class Phone {
        @JavascriptInterface
        fun share(text: String) {
            val send = Intent(Intent.ACTION_SEND).setType("text/plain").putExtra(Intent.EXTRA_TEXT, text)
            startActivity(Intent.createChooser(send, null))
        }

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
