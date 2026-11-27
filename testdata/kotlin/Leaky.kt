package com.example

import android.content.Context
import android.os.Handler

class Leaky(private val activity: Context) {
    private val handler = Handler()

    fun late() {
        handler.postDelayed({ activity.hashCode() }, 5000)
    }

    fun newThing() = 42
}
