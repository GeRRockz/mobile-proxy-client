package ru.gerrockz.kagi.storage

import androidx.room.Embedded
import androidx.room.Relation

/** Подписка вместе с её серверами — для секций экрана серверов. */
data class SubscriptionWithServers(
    @Embedded val subscription: SubscriptionEntity,
    @Relation(parentColumn = "id", entityColumn = "subscriptionId")
    val servers: List<ServerEntity>,
)
