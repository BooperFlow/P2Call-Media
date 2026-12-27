package app.p2call.media

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent

/** После перезагрузки телефона и обновления приложения сервер включается сам, если был включён. */
class StartReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        val ours = intent.action == Intent.ACTION_BOOT_COMPLETED ||
            intent.action == Intent.ACTION_MY_PACKAGE_REPLACED
        // Папка появляется с первым запуском: до него включать нечего.
        if (ours && ServerService.isWanted(context) && ServerService.dir(context).list()?.isNotEmpty() == true) {
            ServerService.start(context)
        }
    }
}
