package ru.gerrockz.kagi.storage

import androidx.room.Entity
import androidx.room.PrimaryKey

@Entity(tableName = "subscriptions")
data class SubscriptionEntity(
    @PrimaryKey(autoGenerate = true) val id: Long = 0,
    val url: String,
    val name: String,
    val updateIntervalMin: Int? = null,
    val lastUpdatedAt: Long? = null,
    val createdAt: Long = System.currentTimeMillis(),
)
