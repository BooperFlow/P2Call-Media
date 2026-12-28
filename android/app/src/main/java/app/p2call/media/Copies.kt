package app.p2call.media

import android.content.Context
import android.content.Intent
import android.net.Uri
import android.provider.DocumentsContract
import android.provider.DocumentsContract.Document
import android.util.Log
import java.io.File
import java.net.HttpURLConnection
import java.net.URL
import org.json.JSONObject

/** Просьба к панели сервера: он работает отдельной программой на этом же телефоне. */
fun panel(context: Context, path: String): HttpURLConnection {
    val door = JSONObject(File(ServerService.dir(context), "panel.json").readText())
    val ask = URL("http://${door.getString("address")}/api/$path").openConnection() as HttpURLConnection
    ask.setRequestProperty("Authorization", "Bearer ${door.getString("token")}")
    ask.connectTimeout = 3000
    return ask
}

/**
 * Ежедневная копия базы. Закрывает её паролем сервер, а в выбранную человеком папку на Android может
 * писать только приложение.
 */
object Copies {
    private const val ACCESS = Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_GRANT_WRITE_URI_PERMISSION

    private fun settings(context: Context) = context.getSharedPreferences("copies", Context.MODE_PRIVATE)

    private fun folder(context: Context) = settings(context).getString("folder", null)?.let(Uri::parse)

    /** Запоминает папку и отдаёт её имя. */
    fun choose(context: Context, tree: Uri): String {
        val before = folder(context)
        context.contentResolver.takePersistableUriPermission(tree, ACCESS)
        settings(context).edit().putString("folder", tree.toString()).apply()
        if (before != null && before != tree) {
            runCatching { context.contentResolver.releasePersistableUriPermission(before, ACCESS) }
        }
        val id = DocumentsContract.getTreeDocumentId(tree)
        return id.substringAfterLast(':').ifEmpty { id }
    }

    /** Делает копию, если пора; `now` — не дожидаясь срока. Пустая строка — всё хорошо. */
    @Synchronized
    fun make(context: Context, now: Boolean = false): String {
        val ask = panel(context, "base/due")
        val plan = try {
            JSONObject(ask.inputStream.bufferedReader().readText())
        } finally {
            ask.disconnect()
        }
        if (!plan.getBoolean("on") || !now && !plan.getBoolean("due")) return ""
        val made = runCatching { write(context, plan) }.onFailure { Log.w("p2call-media", "copy", it) }.isSuccess
        val tell = panel(context, "base/auto/done")
        try {
            tell.requestMethod = "POST"
            tell.doOutput = true
            tell.outputStream.use { it.write("""{"failed":${!made}}""".toByteArray()) }
            tell.responseCode
        } finally {
            tell.disconnect()
        }
        return if (made) "" else "copy_folder"
    }

    private fun write(context: Context, plan: JSONObject) {
        val tree = checkNotNull(folder(context))
        val name = plan.getString("name")
        val files = context.contentResolver
        val old = list(context, tree)
        val place = old[name] ?: checkNotNull(
            DocumentsContract.createDocument(
                files, DocumentsContract.buildDocumentUriUsingTree(tree, DocumentsContract.getTreeDocumentId(tree)),
                "application/octet-stream", name,
            ),
        )
        val ask = panel(context, "base/sealed")
        try {
            check(ask.responseCode == 200)
            files.openOutputStream(place, "wt")!!.use { ask.inputStream.copyTo(it) }
        } catch (error: Exception) {
            // Половина копии хуже, чем никакой: её легко принять за целую.
            runCatching { DocumentsContract.deleteDocument(files, place) }
            throw error
        } finally {
            ask.disconnect()
        }
        val prefix = plan.getString("prefix")
        val shape = Regex(Regex.escape(prefix) + """\d{4}-\d\d-\d\d\.p2c""")
        val ours = (old.filterKeys(shape::matches) + (name to place)).toSortedMap(reverseOrder())
        ours.values.drop(plan.getInt("keep")).forEach { runCatching { DocumentsContract.deleteDocument(files, it) } }
    }

    private fun list(context: Context, tree: Uri): Map<String, Uri> {
        val inside = DocumentsContract.buildChildDocumentsUriUsingTree(tree, DocumentsContract.getTreeDocumentId(tree))
        val found = mutableMapOf<String, Uri>()
        context.contentResolver.query(inside, arrayOf(Document.COLUMN_DOCUMENT_ID, Document.COLUMN_DISPLAY_NAME), null, null, null)!!.use {
            while (it.moveToNext()) found[it.getString(1) ?: continue] = DocumentsContract.buildDocumentUriUsingTree(tree, it.getString(0))
        }
        return found
    }
}
