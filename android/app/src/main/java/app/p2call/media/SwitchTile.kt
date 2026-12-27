package app.p2call.media

import android.service.quicksettings.Tile
import android.service.quicksettings.TileService

/** Плитка в шторке: включает и выключает сервер, не открывая приложение. */
class SwitchTile : TileService() {
    override fun onStartListening() = show(ServerService.running)

    override fun onClick() {
        val on = !ServerService.running
        if (on) ServerService.start(this) else ServerService.stop(this)
        show(on)
    }

    private fun show(on: Boolean) {
        val tile = qsTile ?: return
        tile.state = if (on) Tile.STATE_ACTIVE else Tile.STATE_INACTIVE
        tile.updateTile()
    }
}
