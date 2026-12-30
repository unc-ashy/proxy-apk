package com.lbsg.proxy

import android.content.Intent
import android.os.Bundle
import android.view.View
import android.widget.*
import androidx.appcompat.app.AppCompatActivity
import androidx.core.content.ContextCompat
import androidx.lifecycle.lifecycleScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import okhttp3.*
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.RequestBody.Companion.toRequestBody
import org.json.JSONObject
import java.util.concurrent.TimeUnit

class MainActivity : AppCompatActivity() {

    private val client = OkHttpClient.Builder()
        .connectTimeout(10, TimeUnit.SECONDS)
        .readTimeout(30, TimeUnit.SECONDS)
        .build()

    private val baseUrl = "http://127.0.0.1:8080"
    private var token: String? = null

    private lateinit var statusText: TextView
    private lateinit var startStopBtn: Button
    private lateinit var loginLayout: LinearLayout
    private lateinit var mainLayout: LinearLayout
    private lateinit var accountsList: LinearLayout
    private lateinit var verifyText: TextView
    private lateinit var deviceCodeText: TextView
    private lateinit var usernameEt: EditText
    private lateinit var passwordEt: EditText

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_main)

        statusText = findViewById(R.id.statusText)
        startStopBtn = findViewById(R.id.startStopBtn)
        loginLayout = findViewById(R.id.loginLayout)
        mainLayout = findViewById(R.id.mainLayout)
        accountsList = findViewById(R.id.accountsList)
        verifyText = findViewById(R.id.verifyText)
        deviceCodeText = findViewById(R.id.deviceCodeText)
        usernameEt = findViewById(R.id.usernameEt)
        passwordEt = findViewById(R.id.passwordEt)

        findViewById<Button>(R.id.loginBtn).setOnClickListener { doLogin() }
        findViewById<Button>(R.id.registerBtn).setOnClickListener { doRegister() }
        findViewById<Button>(R.id.addAccountBtn).setOnClickListener { startDeviceCode() }
        findViewById<Button>(R.id.refreshBtn).setOnClickListener { refreshAll() }
        startStopBtn.setOnClickListener { toggleProxy() }

        updateProxyButton()
        // On first open show login/register. After successful login show main.
        showLogin()
    }

    private fun showLogin() {
        loginLayout.visibility = View.VISIBLE
        mainLayout.visibility = View.GONE
    }

    private fun showMain() {
        loginLayout.visibility = View.GONE
        mainLayout.visibility = View.VISIBLE
        refreshAll()
    }

    private fun toggleProxy() {
        if (ProxyService.isRunning) {
            val intent = Intent(this, ProxyService::class.java).apply {
                action = ProxyService.ACTION_STOP
            }
            startService(intent)
            statusText.text = "Stopping…"
        } else {
            ContextCompat.startForegroundService(this, Intent(this, ProxyService::class.java))
            statusText.text = "Starting proxy…"
        }
        startStopBtn.postDelayed({ updateProxyButton() }, 1500)
    }

    private fun updateProxyButton() {
        if (ProxyService.isRunning) {
            startStopBtn.text = "Stop Proxy"
            statusText.text = "Proxy is running on this phone :19132"
        } else {
            startStopBtn.text = "Start Proxy"
            statusText.text = "Proxy stopped"
        }
    }

    private fun doRegister() {
        val user = usernameEt.text.toString().trim()
        val pass = passwordEt.text.toString()
        if (user.isEmpty() || pass.isEmpty()) {
            toast("Username and password required")
            return
        }
        lifecycleScope.launch {
            val ok = apiPost("/api/auth/register", JSONObject().apply {
                put("username", user)
                put("password", pass)
            })
            if (ok != null) {
                toast("Account created – now log in")
            } else {
                toast("Register failed (maybe already exists or proxy not running)")
            }
        }
    }

    private fun doLogin() {
        val user = usernameEt.text.toString().trim()
        val pass = passwordEt.text.toString()
        if (user.isEmpty() || pass.isEmpty()) {
            toast("Username and password required")
            return
        }
        lifecycleScope.launch {
            val body = JSONObject().apply {
                put("username", user)
                put("password", pass)
            }
            val resp = apiPostRaw("/api/auth/login", body)
            if (resp != null && resp.isSuccessful) {
                val json = JSONObject(resp.body?.string() ?: "{}")
                token = json.optString("token")
                if (token.isNullOrEmpty()) {
                    toast("Login failed (no token)")
                } else {
                    showMain()
                    toast("Logged in")
                }
            } else {
                toast("Login failed")
            }
        }
    }

    private fun startDeviceCode() {
        lifecycleScope.launch {
            val json = apiPost("/api/accounts/device-code", JSONObject()) ?: return@launch
            val code = json.optString("code")
            val uri = json.optString("uri", "https://microsoft.com/link")
            val id = json.optString("id")
            deviceCodeText.text = "Code: $code\nOpen: $uri\nWaiting…"
            // poll
            for (i in 1..60) {
                kotlinx.coroutines.delay(3000)
                val poll = apiGet("/api/accounts/device-code/$id") ?: continue
                if (poll.optBoolean("done")) {
                    deviceCodeText.text = "Account added!"
                    refreshAccounts()
                    return@launch
                }
                if (poll.optBoolean("error")) {
                    deviceCodeText.text = "Failed or timed out"
                    return@launch
                }
            }
            deviceCodeText.text = "Timed out"
        }
    }

    private fun refreshAll() {
        refreshAccounts()
        refreshVerify()
    }

    private fun refreshAccounts() {
        lifecycleScope.launch {
            val json = apiGet("/api/accounts") ?: return@launch
            accountsList.removeAllViews()
            val arr = json.optJSONArray("accounts") ?: return@launch
            for (i in 0 until arr.length()) {
                val a = arr.getJSONObject(i)
                val name = a.optString("name", a.optString("id"))
                val selected = a.optBoolean("selected")
                val row = TextView(this@MainActivity).apply {
                    text = if (selected) "● $name (active)" else "○ $name"
                    textSize = 16f
                    setPadding(0, 12, 0, 12)
                    setOnClickListener {
                        lifecycleScope.launch {
                            apiPost("/api/accounts/${a.optString("id")}/select", JSONObject())
                            refreshAccounts()
                        }
                    }
                }
                accountsList.addView(row)
            }
        }
    }

    private fun refreshVerify() {
        lifecycleScope.launch {
            val json = apiGet("/api/verify/status") ?: return@launch
            val code = json.optString("code", "—")
            val status = json.optString("status", "none")
            verifyText.text = "Verify status: $status\nCode: $code"
        }
    }

    private suspend fun apiGet(path: String): JSONObject? = withContext(Dispatchers.IO) {
        try {
            val req = Request.Builder().url("$baseUrl$path").apply {
                token?.let { header("Authorization", "Bearer $it") }
            }.build()
            val resp = client.newCall(req).execute()
            if (!resp.isSuccessful) return@withContext null
            JSONObject(resp.body?.string() ?: "{}")
        } catch (e: Exception) {
            null
        }
    }

    private suspend fun apiPost(path: String, body: JSONObject): JSONObject? {
        val raw = apiPostRaw(path, body) ?: return null
        if (!raw.isSuccessful) return null
        return try {
            JSONObject(raw.body?.string() ?: "{}")
        } catch (e: Exception) {
            JSONObject()
        }
    }

    private suspend fun apiPostRaw(path: String, body: JSONObject): Response? = withContext(Dispatchers.IO) {
        try {
            val media = "application/json".toMediaType()
            val req = Request.Builder()
                .url("$baseUrl$path")
                .post(body.toString().toRequestBody(media))
                .apply { token?.let { header("Authorization", "Bearer $it") } }
                .build()
            client.newCall(req).execute()
        } catch (e: Exception) {
            null
        }
    }

    private fun toast(msg: String) {
        Toast.makeText(this, msg, Toast.LENGTH_SHORT).show()
    }
}
