package com.example

import android.app.PendingIntent
import android.content.Context
import android.content.Intent

class PendingIntents(private val context: Context) {
    fun noFlag(intent: Intent) = PendingIntent.getBroadcast(context, 0, intent, 0)

    fun mutable(intent: Intent) =
        PendingIntent.getBroadcast(context, 0, intent, PendingIntent.FLAG_MUTABLE)

    fun immutable(intent: Intent) =
        PendingIntent.getBroadcast(context, 0, intent, PendingIntent.FLAG_IMMUTABLE)
}
