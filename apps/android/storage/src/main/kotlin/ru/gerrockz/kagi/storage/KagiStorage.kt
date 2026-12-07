package ru.gerrockz.kagi.storage

import android.content.Context
import java.util.concurrent.TimeUnit
import okhttp3.OkHttpClient

/** Точка доступа к хранилищу (БД, выбранный узел, репозитории). Инициализируется один раз. */
object KagiStorage {

    lateinit var database: KagiDatabase
        private set
    lateinit var selectedNodeStore: SelectedNodeStore
        private set
    lateinit var subscriptionRepository: SubscriptionRepository
        private set
    lateinit var serverRepository: ServerRepository
        private set

    val initialized: Boolean get() = ::database.isInitialized

    fun init(context: Context) {
        if (initialized) return
        val appContext = context.applicationContext
        database = KagiDatabase.build(appContext)
        selectedNodeStore = SelectedNodeStore(appContext)
        val client = OkHttpClient.Builder()
            .connectTimeout(SUBSCRIPTION_TIMEOUT_SEC, TimeUnit.SECONDS)
            .readTimeout(SUBSCRIPTION_TIMEOUT_SEC, TimeUnit.SECONDS)
            .writeTimeout(SUBSCRIPTION_TIMEOUT_SEC, TimeUnit.SECONDS)
            .build()
        subscriptionRepository = SubscriptionRepository(appContext, database, selectedNodeStore, client)
        serverRepository = ServerRepository(database, selectedNodeStore)
    }

    private const val SUBSCRIPTION_TIMEOUT_SEC = 15L
}
