package ru.gerrockz.kagi.storage

import androidx.room.Dao
import androidx.room.Delete
import androidx.room.Insert
import androidx.room.OnConflictStrategy
import androidx.room.Query
import androidx.room.Transaction
import kotlinx.coroutines.flow.Flow

@Dao
interface SubscriptionDao {

    @Transaction
    @Query("SELECT * FROM subscriptions ORDER BY createdAt ASC")
    fun observeWithServers(): Flow<List<SubscriptionWithServers>>

    @Query("SELECT * FROM subscriptions WHERE id = :id")
    suspend fun byId(id: Long): SubscriptionEntity?

    @Query("SELECT * FROM subscriptions WHERE url = :url")
    suspend fun byUrl(url: String): SubscriptionEntity?

    @Insert(onConflict = OnConflictStrategy.REPLACE)
    suspend fun upsert(subscription: SubscriptionEntity): Long

    @Query("DELETE FROM subscriptions WHERE id = :id")
    suspend fun deleteById(id: Long)
}

@Dao
interface ServerDao {

    /** Ручные серверы (без подписки) для секции «Вручную». */
    @Query("SELECT * FROM servers WHERE subscriptionId IS NULL ORDER BY sortIndex ASC, id ASC")
    fun observeManual(): Flow<List<ServerEntity>>

    @Query("SELECT * FROM servers WHERE id = :id")
    suspend fun byId(id: Long): ServerEntity?

    @Query("SELECT * FROM servers WHERE subscriptionId = :subscriptionId ORDER BY sortIndex ASC, id ASC")
    suspend fun bySubscription(subscriptionId: Long): List<ServerEntity>

    @Insert(onConflict = OnConflictStrategy.REPLACE)
    suspend fun upsert(server: ServerEntity): Long

    @Insert(onConflict = OnConflictStrategy.REPLACE)
    suspend fun upsertAll(servers: List<ServerEntity>)

    @Delete
    suspend fun delete(server: ServerEntity)

    @Query("DELETE FROM servers WHERE subscriptionId = :subscriptionId")
    suspend fun deleteBySubscription(subscriptionId: Long)

    @Query("SELECT COALESCE(MAX(sortIndex), -1) FROM servers WHERE subscriptionId IS NULL")
    suspend fun maxManualSortIndex(): Int?
}
