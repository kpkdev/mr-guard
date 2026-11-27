package com.example;

import android.content.Context;
import android.webkit.WebView;

public class Leaky {
    private static Context appContext;
    private WebView web;

    public void load() {
        web = new WebView(appContext);
        System.out.println("loaded");
    }
}
